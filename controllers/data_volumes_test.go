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
	"strings"
	"testing"

	eventbrokerv1beta1 "github.com/SolaceProducts/pubsubplus-operator/api/v1beta1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestDesiredDataVolumeSize(t *testing.T) {
	custom := []eventbrokerv1beta1.StorageCustomVolumeMount{{Name: "Primary"}}
	tests := []struct {
		name        string
		storage     eventbrokerv1beta1.Storage
		developer   bool
		nodeType    string
		want        string
		wantManaged bool
		wantErr     bool
	}{
		{"messaging default", eventbrokerv1beta1.Storage{}, false, "message-routing-primary", "30Gi", true, false},
		{"messaging explicit", eventbrokerv1beta1.Storage{MessagingNodeStorageSize: "50Gi"}, false, "message-routing-backup", "50Gi", true, false},
		{"messaging B suffix stripped", eventbrokerv1beta1.Storage{MessagingNodeStorageSize: "50GB"}, false, "message-routing-primary", "50G", true, false},
		{"developer", eventbrokerv1beta1.Storage{MessagingNodeStorageSize: "50Gi"}, true, "message-routing-primary", "7Gi", true, false},
		{"messaging ephemeral", eventbrokerv1beta1.Storage{MessagingNodeStorageSize: "0"}, false, "message-routing-primary", "0", false, false},
		{"monitor default", eventbrokerv1beta1.Storage{}, false, "monitor", "3Gi", true, false},
		{"monitor explicit", eventbrokerv1beta1.Storage{MonitorNodeStorageSize: "5Gi"}, false, "monitor", "5Gi", true, false},
		{"monitor ephemeral", eventbrokerv1beta1.Storage{MonitorNodeStorageSize: "0"}, false, "monitor", "0", false, false},
		{"custom volume mount", eventbrokerv1beta1.Storage{CustomVolumeMount: custom}, false, "message-routing-primary", "0", false, false},
		{"invalid", eventbrokerv1beta1.Storage{MessagingNodeStorageSize: "abc"}, false, "message-routing-primary", "0", true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &eventbrokerv1beta1.PubSubPlusEventBroker{Spec: eventbrokerv1beta1.EventBrokerSpec{Storage: tt.storage, Developer: tt.developer}}
			got, managed, err := desiredDataVolumeSize(m, tt.nodeType)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), "abc") {
				t.Errorf("error %q should name the offending value", err)
			}
			if managed != tt.wantManaged {
				t.Errorf("managed = %v, want %v", managed, tt.wantManaged)
			}
			if got.Cmp(resource.MustParse(tt.want)) != 0 {
				t.Errorf("size = %s, want %s", got.String(), tt.want)
			}
		})
	}
}

func TestEffectiveMaxSpoolUsageMB(t *testing.T) {
	tests := []struct {
		name      string
		developer bool
		scaling   *eventbrokerv1beta1.SystemScaling
		want      int
	}{
		{"default", false, nil, DefaultMessagingNodeMaxSpoolUsage},
		{"developer", true, nil, DefaultDeveloperModeMaxSpoolUsage},
		{"override", false, dvScaling(`{"maxSpoolUsage":20000}`), 20000},
		{"override ignored in developer mode", true, dvScaling(`{"maxSpoolUsage":20000}`), DefaultDeveloperModeMaxSpoolUsage},
		{"scaling parameter", false, dvScaling(`{"maxSpoolUsage":20000,"messagespool_maxspoolusage":30000}`), 30000},
		{"invalid scaling parameter falls back to default", false, dvScaling(`{"messagespool_maxspoolusage":"x"}`), DefaultMessagingNodeMaxSpoolUsage},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &eventbrokerv1beta1.PubSubPlusEventBroker{Spec: eventbrokerv1beta1.EventBrokerSpec{Developer: tt.developer, SystemScaling: tt.scaling}}
			if got := effectiveMaxSpoolUsageMB(m); got != tt.want {
				t.Errorf("effectiveMaxSpoolUsageMB() = %d, want %d", got, tt.want)
			}
		})
	}
}

// dvScaling builds SystemScaling the way it is decoded from a manifest: the embedded
// RawExtension captures the whole object.
func dvScaling(raw string) *eventbrokerv1beta1.SystemScaling {
	return &eventbrokerv1beta1.SystemScaling{RawExtension: runtime.RawExtension{Raw: []byte(raw)}}
}

func TestCreateStatefulsetRejectsInvalidStorageSize(t *testing.T) {
	m := dvBroker("abc")
	r := &PubSubPlusEventBrokerReconciler{Client: fake.NewClientBuilder().WithScheme(dvScheme(t)).Build(), Scheme: dvScheme(t)}
	_, err := r.createStatefulsetForEventBroker(getStatefulsetName(m.Name, "p"), context.Background(), m,
		&corev1.ServiceAccount{}, &corev1.Secret{}, &corev1.Secret{}, &corev1.Secret{})
	if err == nil {
		t.Fatal("expected an error for an invalid storage size instead of a panic")
	}
}

func TestCreateStatefulsetSizesDataVolumeClaimTemplate(t *testing.T) {
	m := dvBroker("50Gi")
	r := &PubSubPlusEventBrokerReconciler{Client: fake.NewClientBuilder().WithScheme(dvScheme(t)).Build(), Scheme: dvScheme(t)}
	sts, err := r.createStatefulsetForEventBroker(getStatefulsetName(m.Name, "p"), context.Background(), m,
		&corev1.ServiceAccount{}, &corev1.Secret{}, &corev1.Secret{}, &corev1.Secret{})
	if err != nil {
		t.Fatal(err)
	}
	vct := dataVolumeClaimTemplate(sts)
	if vct == nil {
		t.Fatal("no data volume claim template")
	}
	if got := vct.Spec.Resources.Requests[corev1.ResourceStorage]; got.Cmp(resource.MustParse("50Gi")) != 0 {
		t.Errorf("template size = %s, want 50Gi", got.String())
	}
}

func dvScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := eventbrokerv1beta1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func dvBroker(messagingSize string) *eventbrokerv1beta1.PubSubPlusEventBroker {
	return &eventbrokerv1beta1.PubSubPlusEventBroker{
		ObjectMeta: metav1.ObjectMeta{Name: "test-broker", Namespace: "default"},
		Spec: eventbrokerv1beta1.EventBrokerSpec{
			Storage: eventbrokerv1beta1.Storage{MessagingNodeStorageSize: messagingSize, UseStorageClass: "expandable"},
		},
	}
}

func dvSts(m *eventbrokerv1beta1.PubSubPlusEventBroker, templateSize string) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: getStatefulsetName(m.Name, "p"), Namespace: m.Namespace, UID: "sts-uid"},
		Spec: appsv1.StatefulSetSpec{
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
				ObjectMeta: metav1.ObjectMeta{Name: dataVolumeName},
				Spec: corev1.PersistentVolumeClaimSpec{Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(templateSize)},
				}},
			}},
		},
	}
}

func dvPvc(sts *appsv1.StatefulSet, storageClass, requested, capacity string, conditions ...corev1.PersistentVolumeClaimCondition) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: dataVolumeClaimName(sts), Namespace: sts.Namespace},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &storageClass,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(requested)},
			},
		},
		Status: corev1.PersistentVolumeClaimStatus{
			Phase:      corev1.ClaimBound,
			Capacity:   corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(capacity)},
			Conditions: conditions,
		},
	}
}

func dvStorageClasses() []client.Object {
	yes, no := true, false
	return []client.Object{
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "expandable"}, AllowVolumeExpansion: &yes},
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "fixed"}, AllowVolumeExpansion: &no},
	}
}

type dvRecorder struct {
	patches      int
	deletes      []*client.DeleteOptions
	statusWrites int
}

func dvReconciler(t *testing.T, m *eventbrokerv1beta1.PubSubPlusEventBroker, rec *dvRecorder, objs ...client.Object) (*PubSubPlusEventBrokerReconciler, *record.FakeRecorder) {
	t.Helper()
	events := record.NewFakeRecorder(100)
	objs = append(objs, m)
	objs = append(objs, dvStorageClasses()...)
	c := fake.NewClientBuilder().WithScheme(dvScheme(t)).
		WithObjects(objs...).
		WithStatusSubresource(m).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				rec.patches++
				return c.Patch(ctx, obj, patch, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				o := &client.DeleteOptions{}
				o.ApplyOptions(opts)
				rec.deletes = append(rec.deletes, o)
				return c.Delete(ctx, obj)
			},
			SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				rec.statusWrites++
				return c.SubResource(subResourceName).Update(ctx, obj, opts...)
			},
		}).Build()
	return &PubSubPlusEventBrokerReconciler{Client: c, Scheme: dvScheme(t), Recorder: events}, events
}

func dvEvents(events *record.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-events.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func dvHasEvent(events []string, substr string) bool {
	for _, e := range events {
		if strings.Contains(e, substr) {
			return true
		}
	}
	return false
}

func dvCondition(t *testing.T, r *PubSubPlusEventBrokerReconciler, m *eventbrokerv1beta1.PubSubPlusEventBroker) *metav1.Condition {
	t.Helper()
	got := &eventbrokerv1beta1.PubSubPlusEventBroker{}
	if err := r.Get(context.Background(), types.NamespacedName{Name: m.Name, Namespace: m.Namespace}, got); err != nil {
		t.Fatal(err)
	}
	c := meta.FindStatusCondition(got.Status.Conditions, DataVolumesReadyCondition)
	if c == nil {
		t.Fatal("DataVolumesReady condition not set")
	}
	return c
}

func dvPvcRequest(t *testing.T, r *PubSubPlusEventBrokerReconciler, sts *appsv1.StatefulSet) resource.Quantity {
	t.Helper()
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.Get(context.Background(), types.NamespacedName{Name: dataVolumeClaimName(sts), Namespace: sts.Namespace}, pvc); err != nil {
		t.Fatal(err)
	}
	return pvc.Spec.Resources.Requests[corev1.ResourceStorage]
}

func TestReconcileDataVolumesGrow(t *testing.T) {
	m := dvBroker("50Gi")
	sts := dvSts(m, "30Gi")
	rec := &dvRecorder{}
	r, events := dvReconciler(t, m, rec, sts, dvPvc(sts, "expandable", "30Gi", "30Gi"))

	res, err := r.reconcileDataVolumes(context.Background(), m, []*appsv1.StatefulSet{nil, nil, sts})
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter <= 0 {
		t.Errorf("result = %+v, want requeue", res)
	}
	if got := dvPvcRequest(t, r, sts); got.Cmp(resource.MustParse("50Gi")) != 0 {
		t.Errorf("PVC request = %s, want 50Gi", got.String())
	}
	if c := dvCondition(t, r, m); c.Reason != VolumeExpansionInProgressReason {
		t.Errorf("condition reason = %s, want %s", c.Reason, VolumeExpansionInProgressReason)
	}
	if !dvHasEvent(dvEvents(events), "VolumeExpansionRequested") {
		t.Error("missing VolumeExpansionRequested event")
	}
	if len(rec.deletes) != 0 {
		t.Error("growing the PVC must not delete anything in the same pass")
	}
}

func TestReconcileDataVolumesShrinkNotSupported(t *testing.T) {
	m := dvBroker("20Gi")
	sts := dvSts(m, "30Gi")
	rec := &dvRecorder{}
	r, events := dvReconciler(t, m, rec, sts, dvPvc(sts, "expandable", "30Gi", "30Gi"))

	res, err := r.reconcileDataVolumes(context.Background(), m, []*appsv1.StatefulSet{sts})
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != 0 || rec.patches != 0 || len(rec.deletes) != 0 {
		t.Errorf("shrink must not change anything: result %+v, patches %d, deletes %d", res, rec.patches, len(rec.deletes))
	}
	c := dvCondition(t, r, m)
	if c.Status != metav1.ConditionFalse || c.Reason != VolumeShrinkNotSupportedReason {
		t.Errorf("condition = %s/%s, want False/%s", c.Status, c.Reason, VolumeShrinkNotSupportedReason)
	}
	if !dvHasEvent(dvEvents(events), "Warning "+VolumeShrinkNotSupportedReason) {
		t.Error("missing VolumeShrinkNotSupported warning event")
	}

	// A second identical pass neither rewrites the status nor repeats the warning
	writes := rec.statusWrites
	if _, err := r.reconcileDataVolumes(context.Background(), m, []*appsv1.StatefulSet{sts}); err != nil {
		t.Fatal(err)
	}
	if rec.statusWrites != writes {
		t.Error("unchanged condition must not be written again")
	}
	if len(dvEvents(events)) != 0 {
		t.Error("unchanged condition must not emit events again")
	}
}

func TestReconcileDataVolumesStorageClassNotExpandable(t *testing.T) {
	m := dvBroker("50Gi")
	sts := dvSts(m, "30Gi")
	rec := &dvRecorder{}
	r, _ := dvReconciler(t, m, rec, sts, dvPvc(sts, "fixed", "30Gi", "30Gi"))

	if _, err := r.reconcileDataVolumes(context.Background(), m, []*appsv1.StatefulSet{sts}); err != nil {
		t.Fatal(err)
	}
	if rec.patches != 0 {
		t.Error("PVC must not be patched when the StorageClass does not allow expansion")
	}
	if c := dvCondition(t, r, m); c.Reason != StorageClassNotExpandableReason {
		t.Errorf("condition reason = %s, want %s", c.Reason, StorageClassNotExpandableReason)
	}
}

func TestReconcileDataVolumesStorageClassMissing(t *testing.T) {
	m := dvBroker("50Gi")
	sts := dvSts(m, "30Gi")
	rec := &dvRecorder{}
	r, _ := dvReconciler(t, m, rec, sts, dvPvc(sts, "gone", "30Gi", "30Gi"))

	if _, err := r.reconcileDataVolumes(context.Background(), m, []*appsv1.StatefulSet{sts}); err != nil {
		t.Fatal(err)
	}
	if rec.patches != 0 {
		t.Error("PVC must not be patched when the StorageClass is missing")
	}
	if c := dvCondition(t, r, m); c.Reason != StorageClassNotExpandableReason || !strings.Contains(c.Message, "not found") {
		t.Errorf("condition = %s %q, want %s mentioning not found", c.Reason, c.Message, StorageClassNotExpandableReason)
	}
}

func TestReconcileDataVolumesRecreatesStatefulSet(t *testing.T) {
	m := dvBroker("50Gi")
	sts := dvSts(m, "30Gi")
	rec := &dvRecorder{}
	r, events := dvReconciler(t, m, rec, sts, dvPvc(sts, "expandable", "50Gi", "50Gi"))
	current := &appsv1.StatefulSet{}
	if err := r.Get(context.Background(), types.NamespacedName{Name: sts.Name, Namespace: sts.Namespace}, current); err != nil {
		t.Fatal(err)
	}

	res, err := r.reconcileDataVolumes(context.Background(), m, []*appsv1.StatefulSet{current})
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter <= 0 {
		t.Errorf("result = %+v, want requeue", res)
	}
	if len(rec.deletes) != 1 {
		t.Fatalf("deletes = %d, want 1", len(rec.deletes))
	}
	opts := rec.deletes[0]
	if opts.PropagationPolicy == nil || *opts.PropagationPolicy != metav1.DeletePropagationOrphan {
		t.Errorf("propagation policy = %v, want Orphan so the pods keep running", opts.PropagationPolicy)
	}
	if opts.Preconditions == nil || opts.Preconditions.UID == nil || *opts.Preconditions.UID != current.UID ||
		opts.Preconditions.ResourceVersion == nil || *opts.Preconditions.ResourceVersion != current.ResourceVersion {
		t.Errorf("preconditions = %+v, want UID and resourceVersion of the StatefulSet", opts.Preconditions)
	}
	err = r.Get(context.Background(), types.NamespacedName{Name: sts.Name, Namespace: sts.Namespace}, &appsv1.StatefulSet{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("StatefulSet still present: %v", err)
	}
	if !dvHasEvent(dvEvents(events), "StatefulSetRecreated") {
		t.Error("missing StatefulSetRecreated event")
	}
}

func TestReconcileDataVolumesExpansionInProgress(t *testing.T) {
	m := dvBroker("50Gi")
	sts := dvSts(m, "50Gi")
	rec := &dvRecorder{}
	pending := corev1.PersistentVolumeClaimCondition{Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: corev1.ConditionTrue}
	r, _ := dvReconciler(t, m, rec, sts, dvPvc(sts, "expandable", "50Gi", "30Gi", pending))

	res, err := r.reconcileDataVolumes(context.Background(), m, []*appsv1.StatefulSet{sts})
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != 0 {
		t.Errorf("in-progress expansion must not block the reconcile, got RequeueAfter %s", res.RequeueAfter)
	}
	if res.PollAfter <= 0 {
		t.Error("in-progress expansion must request a poll")
	}
	c := dvCondition(t, r, m)
	if c.Reason != VolumeExpansionInProgressReason || !strings.Contains(c.Message, "restart") {
		t.Errorf("condition = %s %q, want in progress mentioning the pod restart", c.Reason, c.Message)
	}
	if len(res.Statuses) != 1 || res.Statuses[0].Requested != "50Gi" || res.Statuses[0].Capacity != "30Gi" {
		t.Errorf("statuses = %+v", res.Statuses)
	}
}

func TestReconcileDataVolumesResizeError(t *testing.T) {
	m := dvBroker("50Gi")
	sts := dvSts(m, "50Gi")
	rec := &dvRecorder{}
	failed := corev1.PersistentVolumeClaimCondition{Type: pvcControllerResizeError, Status: corev1.ConditionTrue, Message: "quota exceeded"}
	r, _ := dvReconciler(t, m, rec, sts, dvPvc(sts, "expandable", "50Gi", "30Gi", failed))

	if _, err := r.reconcileDataVolumes(context.Background(), m, []*appsv1.StatefulSet{sts}); err != nil {
		t.Fatal(err)
	}
	if c := dvCondition(t, r, m); c.Reason != VolumeExpansionFailedReason || !strings.Contains(c.Message, "quota exceeded") {
		t.Errorf("condition = %s %q, want %s with the resize error", c.Reason, c.Message, VolumeExpansionFailedReason)
	}
}

func TestReconcileDataVolumesAllGood(t *testing.T) {
	m := dvBroker("50Gi")
	m.Status.Conditions = []metav1.Condition{{Type: DataVolumesReadyCondition, Status: metav1.ConditionFalse, Reason: VolumeExpansionInProgressReason, Message: "expanding"}}
	sts := dvSts(m, "50Gi")
	rec := &dvRecorder{}
	r, events := dvReconciler(t, m, rec, sts, dvPvc(sts, "expandable", "50Gi", "50Gi"))

	res, err := r.reconcileDataVolumes(context.Background(), m, []*appsv1.StatefulSet{sts})
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != 0 || res.PollAfter != 0 || rec.patches != 0 || len(rec.deletes) != 0 {
		t.Errorf("nothing to do expected: result %+v, patches %d, deletes %d", res, rec.patches, len(rec.deletes))
	}
	c := dvCondition(t, r, m)
	if c.Status != metav1.ConditionTrue || c.Reason != AllVolumesAtDesiredSizeReason {
		t.Errorf("condition = %s/%s, want True/%s", c.Status, c.Reason, AllVolumesAtDesiredSizeReason)
	}
	if !dvHasEvent(dvEvents(events), "DataVolumeExpanded") {
		t.Error("finishing an expansion must point out the unchanged spool quota")
	}
}

func TestReconcileDataVolumesSpoolExceedsVolume(t *testing.T) {
	m := dvBroker("5Gi")
	sts := dvSts(m, "5Gi")
	rec := &dvRecorder{}
	r, events := dvReconciler(t, m, rec, sts, dvPvc(sts, "expandable", "5Gi", "5Gi"))

	if _, err := r.reconcileDataVolumes(context.Background(), m, []*appsv1.StatefulSet{sts}); err != nil {
		t.Fatal(err)
	}
	if !dvHasEvent(dvEvents(events), "SpoolExceedsDataVolume") {
		t.Error("default spool quota above the volume capacity must be warned about")
	}
}

func TestReconcileDataVolumesNoManagedVolumes(t *testing.T) {
	m := dvBroker("0")
	sts := dvSts(m, "30Gi")
	sts.Spec.VolumeClaimTemplates = nil
	rec := &dvRecorder{}
	r, _ := dvReconciler(t, m, rec, sts)

	res, err := r.reconcileDataVolumes(context.Background(), m, []*appsv1.StatefulSet{sts})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Statuses) != 0 {
		t.Errorf("statuses = %+v, want none", res.Statuses)
	}
	c := dvCondition(t, r, m)
	if c.Status != metav1.ConditionTrue || !strings.Contains(c.Message, "No operator-managed") {
		t.Errorf("condition = %s %q", c.Status, c.Message)
	}
}

func TestReconcileDataVolumesStorageTypeChange(t *testing.T) {
	m := dvBroker("0")
	sts := dvSts(m, "30Gi")
	rec := &dvRecorder{}
	r, _ := dvReconciler(t, m, rec, sts)

	if _, err := r.reconcileDataVolumes(context.Background(), m, []*appsv1.StatefulSet{sts}); err != nil {
		t.Fatal(err)
	}
	if c := dvCondition(t, r, m); c.Reason != StorageConfigChangeUnsupportedReason {
		t.Errorf("condition reason = %s, want %s", c.Reason, StorageConfigChangeUnsupportedReason)
	}
}

func TestReconcileDataVolumesInvalidSize(t *testing.T) {
	m := dvBroker("abc")
	sts := dvSts(m, "30Gi")
	rec := &dvRecorder{}
	r, _ := dvReconciler(t, m, rec, sts)

	res, err := r.reconcileDataVolumes(context.Background(), m, []*appsv1.StatefulSet{sts})
	if err != nil {
		t.Fatalf("invalid size must be reported in the condition, not as an error: %v", err)
	}
	if res.RequeueAfter != 0 {
		t.Errorf("result = %+v", res)
	}
	if c := dvCondition(t, r, m); c.Reason != InvalidStorageSizeReason {
		t.Errorf("condition reason = %s, want %s", c.Reason, InvalidStorageSizeReason)
	}
}

func TestDataVolumeNeedsRestart(t *testing.T) {
	m := dvBroker("50Gi")
	sts := dvSts(m, "50Gi")
	pod := func(claim string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: sts.Name + "-0", Namespace: m.Namespace},
			Spec: corev1.PodSpec{Volumes: []corev1.Volume{{
				Name:         dataVolumeName,
				VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim}},
			}}},
		}
	}
	tests := []struct {
		name       string
		conditions []corev1.PersistentVolumeClaimCondition
		pod        *corev1.Pod
		want       bool
	}{
		{"file system resize pending", []corev1.PersistentVolumeClaimCondition{{Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: corev1.ConditionTrue}}, pod(dataVolumeClaimName(sts)), true},
		{"resizing only", []corev1.PersistentVolumeClaimCondition{{Type: corev1.PersistentVolumeClaimResizing, Status: corev1.ConditionTrue}}, pod(dataVolumeClaimName(sts)), false},
		{"no conditions", nil, pod(dataVolumeClaimName(sts)), false},
		{"claim missing", []corev1.PersistentVolumeClaimCondition{{Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: corev1.ConditionTrue}}, pod("other"), false},
		{"no data claim", nil, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: m.Namespace}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, _ := dvReconciler(t, m.DeepCopy(), &dvRecorder{}, dvPvc(sts, "expandable", "50Gi", "30Gi", tt.conditions...))
			got, err := r.dataVolumeNeedsRestart(context.Background(), tt.pod)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("dataVolumeNeedsRestart() = %v, want %v", got, tt.want)
			}
		})
	}
}
