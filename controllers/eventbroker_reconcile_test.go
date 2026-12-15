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
	stderrors "errors"
	"testing"
	"time"

	eventbrokerv1beta1 "github.com/SolaceProducts/pubsubplus-operator/api/v1beta1"
	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func ebSignatures() brokerSignatures {
	return brokerSignatures{SpecHash: "spec-hash", TlsSecretHash: "tls-hash"}
}

func ebPod(name, specHash, tlsHash string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Annotations: map[string]string{
			brokerSpecSignatureAnnotationName: specHash,
			tlsSecretSignatureAnnotationName:  tlsHash,
		}},
		Spec: corev1.PodSpec{Volumes: []corev1.Volume{{
			Name:         dataVolumeName,
			VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data-" + name}},
		}}},
	}
}

func ebPvc(name string, conditions ...corev1.PersistentVolumeClaimCondition) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Status:     corev1.PersistentVolumeClaimStatus{Conditions: conditions},
	}
}

var fsResizePending = corev1.PersistentVolumeClaimCondition{
	Type:   corev1.PersistentVolumeClaimFileSystemResizePending,
	Status: corev1.ConditionTrue,
}

func TestPodNeedsRestart(t *testing.T) {
	tests := []struct {
		name   string
		pod    *corev1.Pod
		objs   []client.Object
		pvcErr bool
		want   bool
	}{
		{"up to date", ebPod("p0", "spec-hash", "tls-hash"), nil, false, false},
		{"spec changed", ebPod("p0", "old", "tls-hash"), nil, false, true},
		{"tls secret changed", ebPod("p0", "spec-hash", "old"), nil, false, true},
		{"file system resize pending", ebPod("p0", "spec-hash", "tls-hash"), []client.Object{ebPvc("data-p0", fsResizePending)}, false, true},
		{"resize not pending", ebPod("p0", "spec-hash", "tls-hash"), []client.Object{ebPvc("data-p0",
			corev1.PersistentVolumeClaimCondition{Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: corev1.ConditionFalse})}, false, false},
		{"volume check failure does not block", ebPod("p0", "spec-hash", "tls-hash"), []client.Object{ebPvc("data-p0", fsResizePending)}, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(dvScheme(t)).WithObjects(tt.objs...)
			if tt.pvcErr {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
							return stderrors.New("boom")
						}
						return c.Get(ctx, key, obj, opts...)
					},
				})
			}
			r := &PubSubPlusEventBrokerReconciler{Client: builder.Build()}
			if got := r.podNeedsRestart(context.Background(), logr.Discard(), tt.pod, ebSignatures()); got != tt.want {
				t.Errorf("podNeedsRestart() = %v, want %v", got, tt.want)
			}
		})
	}
}

func ebReconciler(t *testing.T, objs ...client.Object) *PubSubPlusEventBrokerReconciler {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(dvScheme(t)).
		WithObjects(objs...).
		WithStatusSubresource(&eventbrokerv1beta1.PubSubPlusEventBroker{}).
		Build()
	return &PubSubPlusEventBrokerReconciler{Client: c, Scheme: dvScheme(t), Recorder: record.NewFakeRecorder(100)}
}

func ebReconcile(t *testing.T, r *PubSubPlusEventBrokerReconciler, m *eventbrokerv1beta1.PubSubPlusEventBroker) ctrl.Result {
	t.Helper()
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: m.Name, Namespace: m.Namespace}})
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	return res
}

// ebDependencies returns the objects a non-HA broker needs before the StatefulSets step.
func ebDependencies(r *PubSubPlusEventBrokerReconciler, m *eventbrokerv1beta1.PubSubPlusEventBroker) []client.Object {
	svc := r.createServiceForEventBroker(getObjectName("BrokerService", m.Name), m)
	return []client.Object{
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: getObjectName("ServiceAccount", m.Name), Namespace: m.Namespace}},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: getObjectName("Role", m.Name), Namespace: m.Namespace}},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: getObjectName("RoleBinding", m.Name), Namespace: m.Namespace}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: getObjectName("ConfigMap", m.Name), Namespace: m.Namespace}},
		svc,
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: getObjectName("AdminCredentialsSecret", m.Name), Namespace: m.Namespace}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: getObjectName("MonitoringCredentialsSecret", m.Name), Namespace: m.Namespace}},
	}
}

func TestReconcileWaitsForTerminatingStatefulSet(t *testing.T) {
	m := dvBroker("30Gi")
	sts := dvSts(m, "30Gi")
	now := metav1.NewTime(time.Now())
	sts.DeletionTimestamp = &now
	sts.Finalizers = []string{"test.example.com/hold"}

	deps := ebDependencies(&PubSubPlusEventBrokerReconciler{Scheme: dvScheme(t)}, m)
	r := ebReconciler(t, append(deps, m, sts)...)
	res := ebReconcile(t, r, m)

	if res.RequeueAfter != 2*time.Second {
		t.Errorf("RequeueAfter = %v, want 2s", res.RequeueAfter)
	}
	// the StatefulSet is left alone
	got := &appsv1.StatefulSet{}
	if err := r.Get(context.Background(), types.NamespacedName{Name: sts.Name, Namespace: sts.Namespace}, got); err != nil {
		t.Fatal(err)
	}
	if got.DeletionTimestamp == nil {
		t.Error("StatefulSet lost its deletion timestamp")
	}
}

func TestReconcileRequestsDataVolumeExpansion(t *testing.T) {
	m := dvBroker("50Gi")
	sts := dvSts(m, "30Gi")
	deps := ebDependencies(&PubSubPlusEventBrokerReconciler{Scheme: dvScheme(t)}, m)
	objs := append(deps, m, sts, dvPvc(sts, "expandable", "30Gi", "30Gi"))
	r := ebReconciler(t, append(objs, dvStorageClasses()...)...)
	res := ebReconcile(t, r, m)

	if res.RequeueAfter != dataVolumeExpansionRequeue {
		t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, dataVolumeExpansionRequeue)
	}
	if got := dvPvcRequest(t, r, sts); got.String() != "50Gi" {
		t.Errorf("PVC request = %s, want 50Gi", got.String())
	}
}
