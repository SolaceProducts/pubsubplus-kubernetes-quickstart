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
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	eventbrokerv1beta1 "github.com/SolaceProducts/pubsubplus-operator/api/v1beta1"
)

func queueTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := eventbrokerv1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

func eventBroker(name string, namespace string) *eventbrokerv1beta1.PubSubPlusEventBroker {
	return &eventbrokerv1beta1.PubSubPlusEventBroker{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
	}
}

func TestResolveBrokerAutoDiscovery(t *testing.T) {
	scheme := queueTestScheme(t)
	reconciler := &QueueReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(eventBroker("central", "solace-broker")).Build(),
	}
	brokerRef, err := reconciler.resolveBroker(context.Background(), "any-ns")
	if err != nil {
		t.Fatal(err)
	}
	expected := types.NamespacedName{Name: "central", Namespace: "solace-broker"}
	if brokerRef != expected {
		t.Errorf("brokerRef = %v, expected %v", brokerRef, expected)
	}
}

func TestResolveBrokerByName(t *testing.T) {
	scheme := queueTestScheme(t)
	reconciler := &QueueReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(eventBroker("central", "solace-broker"), eventBroker("other", "elsewhere")).Build(),
		Broker: types.NamespacedName{Name: "central"},
	}
	brokerRef, err := reconciler.resolveBroker(context.Background(), "any-ns")
	if err != nil {
		t.Fatal(err)
	}
	if brokerRef.Namespace != "solace-broker" {
		t.Errorf("namespace = %s, expected solace-broker", brokerRef.Namespace)
	}
}

func TestResolveBrokerAmbiguous(t *testing.T) {
	scheme := queueTestScheme(t)
	reconciler := &QueueReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(eventBroker("a", "ns1"), eventBroker("b", "ns2")).Build(),
	}
	if _, err := reconciler.resolveBroker(context.Background(), "any-ns"); err == nil {
		t.Error("expected error for ambiguous broker discovery")
	}
}

func TestResolveBrokerNoneFound(t *testing.T) {
	scheme := queueTestScheme(t)
	reconciler := &QueueReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).Build(),
	}
	_, err := reconciler.resolveBroker(context.Background(), "any-ns")
	if !errors.Is(err, errNoBrokerFound) {
		t.Errorf("expected errNoBrokerFound, got %v", err)
	}
}

func queueSelector(name string, namespace string, brokerRef string, namespaceSelector *metav1.LabelSelector) *eventbrokerv1beta1.QueueSelector {
	return &eventbrokerv1beta1.QueueSelector{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: eventbrokerv1beta1.QueueSelectorSpec{
			EventBrokerRef:    brokerRef,
			NamespaceSelector: namespaceSelector,
		},
	}
}

func namespaceWithLabels(name string, labelSet map[string]string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labelSet}}
}

// A bare selector routes the queues of its own namespace to its local broker
// even when a fully qualified operator default is set (preview environment).
func TestResolveBrokerSelectorOwnNamespace(t *testing.T) {
	scheme := queueTestScheme(t)
	reconciler := &QueueReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(
				eventBroker("preview-broker", "preview-mr-1234"),
				eventBroker("central", "solace-broker"),
				queueSelector("local", "preview-mr-1234", "", nil),
			).Build(),
		Broker: types.NamespacedName{Name: "central", Namespace: "solace-broker"},
	}
	brokerRef, err := reconciler.resolveBroker(context.Background(), "preview-mr-1234")
	if err != nil {
		t.Fatal(err)
	}
	expected := types.NamespacedName{Name: "preview-broker", Namespace: "preview-mr-1234"}
	if brokerRef != expected {
		t.Errorf("brokerRef = %v, expected %v", brokerRef, expected)
	}

	// Queues elsewhere are untouched by the selector and fall back.
	brokerRef, err = reconciler.resolveBroker(context.Background(), "tenant-a-dev")
	if err != nil {
		t.Fatal(err)
	}
	if brokerRef.Name != "central" {
		t.Errorf("fallback brokerRef = %v, expected central", brokerRef)
	}
}

func TestResolveBrokerSelectorByNamespaceLabels(t *testing.T) {
	scheme := queueTestScheme(t)
	reconciler := &QueueReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(
				eventBroker("central", "solace-broker"),
				eventBroker("other", "solace-op"),
				namespaceWithLabels("tenant-a-dev", map[string]string{"solace-queues": "tenant-a"}),
				queueSelector("tenant-a", "solace-broker", "central",
					&metav1.LabelSelector{MatchLabels: map[string]string{"solace-queues": "tenant-a"}}),
			).Build(),
	}
	brokerRef, err := reconciler.resolveBroker(context.Background(), "tenant-a-dev")
	if err != nil {
		t.Fatal(err)
	}
	expected := types.NamespacedName{Name: "central", Namespace: "solace-broker"}
	if brokerRef != expected {
		t.Errorf("brokerRef = %v, expected %v", brokerRef, expected)
	}
}

func TestResolveBrokerSelectorConflict(t *testing.T) {
	scheme := queueTestScheme(t)
	reconciler := &QueueReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(
				eventBroker("a", "ns-a"),
				eventBroker("b", "ns-b"),
				namespaceWithLabels("tenant", map[string]string{"team": "x"}),
				queueSelector("s1", "ns-a", "a", &metav1.LabelSelector{MatchLabels: map[string]string{"team": "x"}}),
				queueSelector("s2", "ns-b", "b", &metav1.LabelSelector{MatchLabels: map[string]string{"team": "x"}}),
			).Build(),
	}
	if _, err := reconciler.resolveBroker(context.Background(), "tenant"); err == nil {
		t.Error("expected error for conflicting QueueSelectors")
	}
}

func TestResolveBrokerSelectorsAgreeingOnOneBroker(t *testing.T) {
	scheme := queueTestScheme(t)
	reconciler := &QueueReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(
				eventBroker("central", "solace-broker"),
				namespaceWithLabels("tenant", map[string]string{"team": "x"}),
				queueSelector("s1", "solace-broker", "central", &metav1.LabelSelector{MatchLabels: map[string]string{"team": "x"}}),
				queueSelector("s2", "solace-broker", "", &metav1.LabelSelector{MatchLabels: map[string]string{"team": "x"}}),
			).Build(),
	}
	brokerRef, err := reconciler.resolveBroker(context.Background(), "tenant")
	if err != nil {
		t.Fatal(err)
	}
	if brokerRef.Name != "central" {
		t.Errorf("brokerRef = %v, expected central", brokerRef)
	}
}

func deletedQueue(name string, namespace string) *eventbrokerv1beta1.Queue {
	now := metav1.Now()
	return &eventbrokerv1beta1.Queue{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         namespace,
			DeletionTimestamp: &now,
			Finalizers:        []string{solaceQueueFinalizer},
		},
	}
}

func terminating(object metav1.Object) {
	now := metav1.Now()
	object.SetDeletionTimestamp(&now)
	object.SetFinalizers(append(object.GetFinalizers(), "kubernetes"))
}

// adminSecret makes the SEMP client constructible: a finalize test that
// wrongly reaches SEMP fails with a connection error instead of silently
// passing through the secret-not-found release.
func adminSecret(brokerName string, namespace string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: getObjectName("AdminCredentialsSecret", brokerName), Namespace: namespace},
		Data:       map[string][]byte{secretKeyName: []byte("test")},
	}
}

func assertReleased(t *testing.T, reconciler *QueueReconciler, queue *eventbrokerv1beta1.Queue) {
	t.Helper()
	if _, err := reconciler.finalize(context.Background(), queue); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	err := reconciler.Get(context.Background(), types.NamespacedName{Name: queue.Name, Namespace: queue.Namespace}, &eventbrokerv1beta1.Queue{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("queue still present after finalize, get = %v", err)
	}
}

func TestFinalizeBrokerGone(t *testing.T) {
	scheme := queueTestScheme(t)
	queue := deletedQueue("orders", "preview-mr-1234")
	reconciler := &QueueReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(queue).Build(),
	}
	assertReleased(t, reconciler, queue)
}

func TestFinalizeBrokerTerminating(t *testing.T) {
	scheme := queueTestScheme(t)
	broker := eventBroker("preview-broker", "preview-mr-1234")
	terminating(broker)
	queue := deletedQueue("orders", "preview-mr-1234")
	reconciler := &QueueReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(queue, broker, namespaceWithLabels("preview-mr-1234", nil),
				adminSecret("preview-broker", "preview-mr-1234")).Build(),
	}
	assertReleased(t, reconciler, queue)
}

func TestFinalizeAdminSecretGone(t *testing.T) {
	scheme := queueTestScheme(t)
	queue := deletedQueue("orders", "preview-mr-1234")
	reconciler := &QueueReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(queue, namespaceWithLabels("preview-mr-1234", nil),
				eventBroker("preview-broker", "preview-mr-1234")).Build(),
	}
	assertReleased(t, reconciler, queue)
}

func TestFinalizeBrokerNamespaceTerminating(t *testing.T) {
	scheme := queueTestScheme(t)
	namespace := namespaceWithLabels("preview-mr-1234", nil)
	terminating(namespace)
	queue := deletedQueue("orders", "preview-mr-1234")
	reconciler := &QueueReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(queue, namespace, eventBroker("preview-broker", "preview-mr-1234"),
				adminSecret("preview-broker", "preview-mr-1234")).Build(),
	}
	assertReleased(t, reconciler, queue)
}

// A live broker+secret is present so a dropped guard would hit real SEMP (unreachable) instead of finishing instantly.
func TestFinalizeRetainPolicySkipsCleanup(t *testing.T) {
	scheme := queueTestScheme(t)
	queue := deletedQueue("orders", "preview-mr-1234")
	queue.Spec.ReclaimPolicy = eventbrokerv1beta1.QueueReclaimRetain
	reconciler := &QueueReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(queue, eventBroker("preview-broker", "preview-mr-1234"),
				namespaceWithLabels("preview-mr-1234", nil),
				adminSecret("preview-broker", "preview-mr-1234")).Build(),
		Recorder: record.NewFakeRecorder(1),
	}
	assertReleased(t, reconciler, queue)
}

// An empty ReclaimPolicy (Queues created before the field existed) still takes the delete branch.
func TestFinalizeDeletePolicyIsDefault(t *testing.T) {
	scheme := queueTestScheme(t)
	queue := deletedQueue("orders", "preview-mr-1234")
	reconciler := &QueueReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(queue).Build(),
	}
	assertReleased(t, reconciler, queue)
}

func TestQueueReclaimPolicyDefaultsToDelete(t *testing.T) {
	tests := []struct {
		name   string
		policy eventbrokerv1beta1.QueueReclaimPolicy
		want   eventbrokerv1beta1.QueueReclaimPolicy
	}{
		{"empty defaults to delete", "", eventbrokerv1beta1.QueueReclaimDelete},
		{"explicit delete", eventbrokerv1beta1.QueueReclaimDelete, eventbrokerv1beta1.QueueReclaimDelete},
		{"explicit retain", eventbrokerv1beta1.QueueReclaimRetain, eventbrokerv1beta1.QueueReclaimRetain},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			queue := &eventbrokerv1beta1.Queue{Spec: eventbrokerv1beta1.QueueSpec{ReclaimPolicy: test.policy}}
			if got := queueReclaimPolicy(queue); got != test.want {
				t.Errorf("queueReclaimPolicy() = %q, expected %q", got, test.want)
			}
		})
	}
}

func TestSempBaseURL(t *testing.T) {
	serviceWithPorts := &corev1.Service{Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{
		{Name: tcpSempPortName, Port: 18080},
		{Name: tlsSempPortName, Port: 11943},
	}}}
	serviceName := getObjectName("BrokerService", "broker")
	tests := []struct {
		name       string
		tlsEnabled bool
		service    *corev1.Service
		want       string
	}{
		{"plain SEMP default port", false, nil, "http://" + serviceName + ".ns.svc:8080"},
		{"TLS SEMP default port", true, nil, "https://" + serviceName + ".ns.svc:1943"},
		{"plain SEMP port from service", false, serviceWithPorts, "http://" + serviceName + ".ns.svc:18080"},
		{"TLS SEMP port from service", true, serviceWithPorts, "https://" + serviceName + ".ns.svc:11943"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			broker := eventBroker("broker", "ns")
			broker.Spec.BrokerTLS.Enabled = test.tlsEnabled

			got := sempBaseURL(broker, test.service)

			if got != test.want {
				t.Errorf("sempBaseURL() = %q, expected %q", got, test.want)
			}
		})
	}
}

func TestResolveBrokerSelectorMissingBroker(t *testing.T) {
	scheme := queueTestScheme(t)
	reconciler := &QueueReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(queueSelector("local", "preview-mr-1234", "", nil)).Build(),
	}
	_, err := reconciler.resolveBroker(context.Background(), "preview-mr-1234")
	if !errors.Is(err, errNoBrokerFound) {
		t.Errorf("expected errNoBrokerFound, got %v", err)
	}
}
