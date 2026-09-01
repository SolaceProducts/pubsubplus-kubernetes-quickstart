/*
Copyright 2023 Solace Corporation

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	eventbrokerv1beta1 "github.com/SolaceProducts/pubsubplus-operator/api/v1beta1"
)

func TestQueueAttributesDefaults(t *testing.T) {
	attributes := queueAttributes(eventbrokerv1beta1.QueueSpec{User: "my-service"})

	expectations := map[string]interface{}{
		"owner":                              "my-service",
		"accessType":                         "non-exclusive",
		"deadMsgQueue":                       "#nodmq",
		"ingressEnabled":                     true,
		"egressEnabled":                      true,
		"maxMsgSize":                         int64(10000000),
		"maxMsgSpoolUsage":                   int64(1000),
		"maxBindCount":                       int64(1000),
		"maxDeliveredUnackedMsgsPerFlow":     int64(10000),
		"permission":                         "no-access",
		"redeliveryEnabled":                  true,
		"respectTtlEnabled":                  true,
		"deliveryCountEnabled":               false,
		"rejectMsgToSenderOnDiscardBehavior": "never",
	}
	for attribute, expected := range expectations {
		if got := attributes[attribute]; got != expected {
			t.Errorf("%s = %v (%T), expected %v (%T)", attribute, got, got, expected, expected)
		}
	}
	threshold, ok := attributes["eventMsgSpoolUsageThreshold"].(map[string]interface{})
	if !ok || threshold["clearPercent"] != 18 || threshold["setPercent"] != 25 {
		t.Errorf("eventMsgSpoolUsageThreshold = %v", attributes["eventMsgSpoolUsageThreshold"])
	}
}

func TestQueueAttributesOverrides(t *testing.T) {
	size := int64(50)
	exclusiveFalse := false
	attributes := queueAttributes(eventbrokerv1beta1.QueueSpec{
		User:                    "svc",
		AccessType:              "exclusive",
		MaxMessageSizeMegabytes: &size,
		IngressEnabled:          &exclusiveFalse,
	})
	if attributes["accessType"] != "exclusive" {
		t.Errorf("accessType = %v", attributes["accessType"])
	}
	if attributes["maxMsgSize"] != int64(50000000) {
		t.Errorf("maxMsgSize = %v", attributes["maxMsgSize"])
	}
	if attributes["ingressEnabled"] != false {
		t.Errorf("ingressEnabled = %v", attributes["ingressEnabled"])
	}
}

func TestPutQueue(t *testing.T) {
	var receivedMethod, receivedPath string
	var receivedBody map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedMethod, receivedPath = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&receivedBody)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"meta": map[string]interface{}{"responseCode": 200}})
	}))
	defer server.Close()

	sempClient := NewSempClient(server.URL, "admin", "secret", false)
	if err := sempClient.PutQueue(context.Background(), "my-vpn", "my-queue", map[string]interface{}{"owner": "svc"}); err != nil {
		t.Fatal(err)
	}
	if receivedMethod != http.MethodPut || receivedPath != "/SEMP/v2/config/msgVpns/my-vpn/queues/my-queue" {
		t.Errorf("unexpected request %s %s", receivedMethod, receivedPath)
	}
	if receivedBody["owner"] != "svc" {
		t.Errorf("unexpected body %v", receivedBody)
	}
}

func TestDeleteQueueToleratesNotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"meta": map[string]interface{}{
				"responseCode": 400,
				"error":        map[string]string{"status": "NOT_FOUND", "description": "no such queue"},
			},
		})
	}))
	defer server.Close()

	sempClient := NewSempClient(server.URL, "admin", "secret", false)
	if err := sempClient.DeleteQueue(context.Background(), "my-vpn", "gone"); err != nil {
		t.Errorf("expected NOT_FOUND to be tolerated, got %v", err)
	}
}

func TestListQueueSubscriptionsPaging(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") == "" {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"data": []map[string]string{{"subscriptionTopic": "a/>"}},
				"meta": map[string]interface{}{
					"paging": map[string]string{
						"nextPageUri": server.URL + r.URL.Path + "?cursor=next",
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"data": []map[string]string{{"subscriptionTopic": "b/>"}},
			"meta": map[string]interface{}{},
		})
	}))
	defer server.Close()

	sempClient := NewSempClient(server.URL, "admin", "secret", false)
	subscriptions, err := sempClient.ListQueueSubscriptions(context.Background(), "my-vpn", "my-queue")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(subscriptions, []string{"a/>", "b/>"}) {
		t.Errorf("subscriptions = %v", subscriptions)
	}
}

func TestDeleteQueueSubscriptionEscapesTopic(t *testing.T) {
	var receivedPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.EscapedPath()
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"meta": map[string]interface{}{"responseCode": 200}})
	}))
	defer server.Close()

	sempClient := NewSempClient(server.URL, "admin", "secret", false)
	if err := sempClient.DeleteQueueSubscription(context.Background(), "my-vpn", "my-queue", "orders/eu/>"); err != nil {
		t.Fatal(err)
	}
	expected := "/SEMP/v2/config/msgVpns/my-vpn/queues/my-queue/subscriptions/orders%2Feu%2F%3E"
	if receivedPath != expected {
		t.Errorf("path = %s, expected %s", receivedPath, expected)
	}
}
