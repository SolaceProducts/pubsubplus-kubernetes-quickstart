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

// SEMPv2 queue and queue subscription management

package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const sempNotFoundStatus = "NOT_FOUND"

type sempError struct {
	HTTPStatus int
	Status     string
	Message    string
}

func (e *sempError) Error() string {
	return fmt.Sprintf("SEMP request failed (HTTP %d): %s %s", e.HTTPStatus, e.Status, e.Message)
}

func isSempNotFound(err error) bool {
	sempErr, ok := err.(*sempError)
	return ok && sempErr.Status == sempNotFoundStatus
}

// doSemp executes a SEMPv2 request and decodes the response envelope into
// out (may be nil). Non-2xx responses return a *sempError.
func (s *SempClient) doSemp(ctx context.Context, method string, path string, requestBody interface{}, out interface{}) error {
	var bodyReader io.Reader
	if requestBody != nil {
		payload, err := json.Marshal(requestBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.BaseURL+path, bodyReader)
	if err != nil {
		return err
	}
	req.SetBasicAuth(s.Username, s.Password)
	if requestBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var envelope struct {
			Meta sempMeta `json:"meta"`
		}
		_ = json.Unmarshal(responseBody, &envelope)
		return &sempError{
			HTTPStatus: resp.StatusCode,
			Status:     envelope.Meta.Error.Status,
			Message:    envelope.Meta.Error.Description,
		}
	}
	if out != nil {
		if err := json.Unmarshal(responseBody, out); err != nil {
			return fmt.Errorf("unexpected SEMP response: %w", err)
		}
	}
	return nil
}

func queuePath(msgVpn string, queue string) string {
	return fmt.Sprintf("/SEMP/v2/config/msgVpns/%s/queues/%s", url.PathEscape(msgVpn), url.PathEscape(queue))
}

// PutQueue creates or replaces the queue; unset attributes revert to their
// SEMP defaults, so the call is fully declarative.
func (s *SempClient) PutQueue(ctx context.Context, msgVpn string, queue string, attributes map[string]interface{}) error {
	return s.doSemp(ctx, http.MethodPut, queuePath(msgVpn, queue), attributes, nil)
}

// DeleteQueue removes the queue; a missing queue is not an error.
func (s *SempClient) DeleteQueue(ctx context.Context, msgVpn string, queue string) error {
	err := s.doSemp(ctx, http.MethodDelete, queuePath(msgVpn, queue), nil, nil)
	if err != nil && isSempNotFound(err) {
		return nil
	}
	return err
}

// ListQueueSubscriptions returns all topic subscriptions of the queue,
// following SEMP paging.
func (s *SempClient) ListQueueSubscriptions(ctx context.Context, msgVpn string, queue string) ([]string, error) {
	var subscriptions []string
	path := queuePath(msgVpn, queue) + "/subscriptions?count=100"
	for path != "" {
		var response struct {
			Data []struct {
				SubscriptionTopic string `json:"subscriptionTopic"`
			} `json:"data"`
			Meta struct {
				Paging struct {
					NextPageUri string `json:"nextPageUri"`
				} `json:"paging"`
			} `json:"meta"`
		}
		if err := s.doSemp(ctx, http.MethodGet, path, nil, &response); err != nil {
			return nil, err
		}
		for _, entry := range response.Data {
			subscriptions = append(subscriptions, entry.SubscriptionTopic)
		}
		path = strings.TrimPrefix(response.Meta.Paging.NextPageUri, s.BaseURL)
	}
	return subscriptions, nil
}

func (s *SempClient) CreateQueueSubscription(ctx context.Context, msgVpn string, queue string, topic string) error {
	return s.doSemp(ctx, http.MethodPost, queuePath(msgVpn, queue)+"/subscriptions",
		map[string]string{"subscriptionTopic": topic}, nil)
}

func (s *SempClient) DeleteQueueSubscription(ctx context.Context, msgVpn string, queue string, topic string) error {
	err := s.doSemp(ctx, http.MethodDelete, queuePath(msgVpn, queue)+"/subscriptions/"+url.PathEscape(topic), nil, nil)
	if err != nil && isSempNotFound(err) {
		return nil
	}
	return err
}
