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
	"fmt"
	"sort"
	"strings"
	"time"

	eventbrokerv1beta1 "github.com/SolaceProducts/pubsubplus-operator/api/v1beta1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
)

// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups="storage.k8s.io",resources=storageclasses,verbs=get;list;watch

const (
	dataVolumeName = "data"

	dataVolumeExpansionRequeue   = 10 * time.Second
	dataVolumeFailureRequeue     = 30 * time.Second
	dataVolumeStsRecreateRequeue = 2 * time.Second
	dataVolumeProgressPoll       = 15 * time.Second
)

// PVC resize failure markers, spelled out because the vendored k8s.io/api predates the Kubernetes
// 1.31 names; the *ResizeFailed statuses are their pre-1.31 spelling.
const (
	pvcControllerResizeError corev1.PersistentVolumeClaimConditionType = "ControllerResizeError"
	pvcNodeResizeError       corev1.PersistentVolumeClaimConditionType = "NodeResizeError"

	pvcControllerResizeInfeasible corev1.ClaimResourceStatus = "ControllerResizeInfeasible"
	pvcNodeResizeInfeasible       corev1.ClaimResourceStatus = "NodeResizeInfeasible"
	pvcControllerResizeFailed     corev1.ClaimResourceStatus = "ControllerResizeFailed"
	pvcNodeResizeFailed           corev1.ClaimResourceStatus = "NodeResizeFailed"
)

// dataVolumesResult is the outcome of one reconcileDataVolumes pass.
type dataVolumesResult struct {
	// RequeueAfter > 0 means a write was done (or is blocked); the caller should return and requeue
	RequeueAfter time.Duration
	// PollAfter > 0 means an expansion is in progress; the caller should continue the reconcile
	// and requeue after this instead of its steady-state interval
	PollAfter time.Duration
	// Reason describes the pass when RequeueAfter > 0
	Reason string
	// Statuses reports every operator-managed data volume found
	Statuses []eventbrokerv1beta1.DataVolumeStatus
}

// dataVolumeIssue is one finding that keeps DataVolumesReady from being True.
type dataVolumeIssue struct {
	reason  ConditionReason
	message string
	// warn emits a Warning event for the issue when the condition changes
	warn bool
}

func dataVolumeIssueSeverity(reason ConditionReason) int {
	switch reason {
	case VolumeExpansionFailedReason:
		return 3
	case VolumeShrinkNotSupportedReason, StorageClassNotExpandableReason, StorageConfigChangeUnsupportedReason, InvalidStorageSizeReason:
		return 2
	default:
		return 1
	}
}

func dataVolumeClaimName(sts *appsv1.StatefulSet) string {
	return dataVolumeName + "-" + sts.Name + "-0"
}

func dataVolumeClaimTemplate(sts *appsv1.StatefulSet) *corev1.PersistentVolumeClaim {
	for i := range sts.Spec.VolumeClaimTemplates {
		if sts.Spec.VolumeClaimTemplates[i].Name == dataVolumeName {
			return &sts.Spec.VolumeClaimTemplates[i]
		}
	}
	return nil
}

// reconcileDataVolumes brings the data PersistentVolumeClaims of the broker nodes to the size
// requested in the spec. VolumeClaimTemplates are immutable, so the PVCs are expanded directly
// and the StatefulSet is then recreated with its pods orphaned to pick up the new template.
// stss are expected in the order monitor, backup, primary; nil entries are skipped.
// At most one write is done per pass; the result then asks the caller to requeue.
func (r *PubSubPlusEventBrokerReconciler) reconcileDataVolumes(ctx context.Context, m *eventbrokerv1beta1.PubSubPlusEventBroker, stss []*appsv1.StatefulSet) (dataVolumesResult, error) {
	result := dataVolumesResult{}
	var issues []dataVolumeIssue
	managedVolumes := 0
	// capacities of the messaging node volumes, to compare with the spool quota
	messagingCapacities := map[string]resource.Quantity{}

	finish := func() (dataVolumesResult, error) {
		r.setDataVolumesCondition(ctx, m, managedVolumes, issues, messagingCapacities)
		return result, nil
	}

	for _, sts := range stss {
		if sts == nil {
			continue
		}
		nodeType := getBrokerNodeType(sts.Name)
		log := ctrllog.FromContext(ctx).WithValues("StatefulSet.Name", sts.Name, "node", nodeType)

		if sts.DeletionTimestamp != nil {
			log.Info("StatefulSet is being deleted, waiting before checking its data volume")
			issues = append(issues, dataVolumeIssue{reason: VolumeExpansionInProgressReason, message: fmt.Sprintf("StatefulSet %s is being recreated", sts.Name)})
			result.RequeueAfter, result.Reason = dataVolumeStsRecreateRequeue, "waiting for StatefulSet "+sts.Name+" deletion"
			return finish()
		}

		desired, managed, err := desiredDataVolumeSize(m, nodeType)
		if err != nil {
			log.Info("Invalid storage size, skipping data volume", "error", err.Error())
			issues = append(issues, dataVolumeIssue{reason: InvalidStorageSizeReason, message: err.Error(), warn: true})
			continue
		}
		vct := dataVolumeClaimTemplate(sts)
		if !managed {
			if vct != nil {
				msg := fmt.Sprintf("StatefulSet %s has a persistent data volume claim template but the spec now requests ephemeral storage or a custom volume mount; changing the storage type of an existing broker node is not supported", sts.Name)
				log.Info(msg)
				issues = append(issues, dataVolumeIssue{reason: StorageConfigChangeUnsupportedReason, message: msg, warn: true})
				continue
			}
			log.V(1).Info("Data volume not managed by the operator (ephemeral storage or custom volume mount)")
			continue
		}
		managedVolumes++
		if vct == nil {
			msg := fmt.Sprintf("StatefulSet %s has no data volume claim template but the spec now requests persistent storage; changing the storage type of an existing broker node is not supported", sts.Name)
			log.Info(msg)
			issues = append(issues, dataVolumeIssue{reason: StorageConfigChangeUnsupportedReason, message: msg, warn: true})
			continue
		}

		claimName := dataVolumeClaimName(sts)
		pvc := &corev1.PersistentVolumeClaim{}
		if err := r.Get(ctx, types.NamespacedName{Name: claimName, Namespace: sts.Namespace}, pvc); err != nil {
			if apierrors.IsNotFound(err) {
				log.V(1).Info("Data volume claim not created yet", "PersistentVolumeClaim.Name", claimName)
				continue
			}
			return result, err
		}
		log = log.WithValues("PersistentVolumeClaim.Name", claimName)
		current := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
		capacity, hasCapacity := pvc.Status.Capacity[corev1.ResourceStorage]
		status := eventbrokerv1beta1.DataVolumeStatus{Node: nodeType, ClaimName: claimName, Requested: current.String()}
		if hasCapacity {
			status.Capacity = capacity.String()
			if nodeType != "monitor" {
				messagingCapacities[claimName] = capacity
			}
		}
		result.Statuses = append(result.Statuses, status)

		switch desired.Cmp(current) {
		case -1:
			msg := fmt.Sprintf("PVC %s requests %s, shrinking it to %s is not supported", claimName, current.String(), desired.String())
			log.Info(msg)
			issues = append(issues, dataVolumeIssue{reason: VolumeShrinkNotSupportedReason, message: msg, warn: true})
			continue
		case 1:
			if issue, ok, err := r.checkStorageClassExpandable(ctx, pvc); err != nil {
				return result, err
			} else if !ok {
				log.Info(issue.message)
				issues = append(issues, issue)
				continue
			}
			base := pvc.DeepCopy()
			if pvc.Spec.Resources.Requests == nil {
				pvc.Spec.Resources.Requests = corev1.ResourceList{}
			}
			pvc.Spec.Resources.Requests[corev1.ResourceStorage] = desired
			if err := r.Patch(ctx, pvc, client.MergeFrom(base)); err != nil {
				msg := fmt.Sprintf("Failed to request expansion of PVC %s from %s to %s: %s", claimName, current.String(), desired.String(), err.Error())
				log.Info(msg)
				r.Recorder.Event(m, corev1.EventTypeWarning, VolumeExpansionFailedReason, msg)
				issues = append(issues, dataVolumeIssue{reason: VolumeExpansionFailedReason, message: msg})
				result.RequeueAfter, result.Reason = dataVolumeFailureRequeue, "expansion of PVC "+claimName+" failed"
				return finish()
			}
			msg := fmt.Sprintf("Requested expansion of PVC %s from %s to %s", claimName, current.String(), desired.String())
			log.Info(msg)
			r.Recorder.Event(m, corev1.EventTypeNormal, "VolumeExpansionRequested", msg)
			issues = append(issues, dataVolumeIssue{reason: VolumeExpansionInProgressReason, message: msg})
			result.RequeueAfter, result.Reason = dataVolumeExpansionRequeue, "expansion of PVC "+claimName+" requested"
			return finish()
		}

		// The PVC requests the desired size; bring the claim template in line
		template := vct.Spec.Resources.Requests[corev1.ResourceStorage]
		switch template.Cmp(desired) {
		case -1:
			uid, resourceVersion := sts.UID, sts.ResourceVersion
			if err := r.Delete(ctx, sts,
				client.PropagationPolicy(metav1.DeletePropagationOrphan),
				client.Preconditions{UID: &uid, ResourceVersion: &resourceVersion},
			); err != nil {
				if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
					log.Info("StatefulSet changed before it could be recreated, retrying", "error", err.Error())
					result.RequeueAfter, result.Reason = dataVolumeStsRecreateRequeue, "StatefulSet "+sts.Name+" changed"
					return finish()
				}
				return result, err
			}
			msg := fmt.Sprintf("Recreating StatefulSet %s to update its volume claim template to %s; pods keep running", sts.Name, desired.String())
			log.Info(msg)
			r.Recorder.Event(m, corev1.EventTypeNormal, "StatefulSetRecreated", msg)
			issues = append(issues, dataVolumeIssue{reason: VolumeExpansionInProgressReason, message: msg})
			result.RequeueAfter, result.Reason = dataVolumeStsRecreateRequeue, "StatefulSet "+sts.Name+" deleted for recreation"
			return finish()
		case 1:
			msg := fmt.Sprintf("StatefulSet %s volume claim template requests %s, shrinking it to %s is not supported", sts.Name, template.String(), desired.String())
			log.Info(msg)
			issues = append(issues, dataVolumeIssue{reason: VolumeShrinkNotSupportedReason, message: msg, warn: true})
			continue
		}

		if pvc.Status.Phase != corev1.ClaimBound || !hasCapacity {
			log.V(1).Info("Data volume claim not bound yet")
			continue
		}
		if capacity.Cmp(desired) < 0 {
			issue := describeDataVolumeResize(pvc, desired)
			log.Info("Data volume expansion not finished", "requested", desired.String(), "capacity", capacity.String(), "detail", issue.message)
			issues = append(issues, issue)
			result.PollAfter = dataVolumeProgressPoll
			continue
		}
		log.V(1).Info("Data volume at desired size", "requested", desired.String(), "capacity", capacity.String())
	}
	return finish()
}

// checkStorageClassExpandable reports whether the StorageClass of pvc allows volume expansion.
// Without a StorageClass name the expansion is attempted anyway.
func (r *PubSubPlusEventBrokerReconciler) checkStorageClassExpandable(ctx context.Context, pvc *corev1.PersistentVolumeClaim) (dataVolumeIssue, bool, error) {
	if pvc.Spec.StorageClassName == nil || *pvc.Spec.StorageClassName == "" {
		return dataVolumeIssue{}, true, nil
	}
	scName := *pvc.Spec.StorageClassName
	sc := &storagev1.StorageClass{}
	if err := r.Get(ctx, types.NamespacedName{Name: scName}, sc); err != nil {
		switch {
		case apierrors.IsNotFound(err):
			return dataVolumeIssue{reason: StorageClassNotExpandableReason, warn: true,
				message: fmt.Sprintf("Cannot expand PVC %s: StorageClass %s not found", pvc.Name, scName)}, false, nil
		case apierrors.IsForbidden(err):
			return dataVolumeIssue{reason: VolumeExpansionFailedReason, warn: true,
				message: fmt.Sprintf("Cannot expand PVC %s: not allowed to read StorageClass %s: %s", pvc.Name, scName, err.Error())}, false, nil
		default:
			return dataVolumeIssue{}, false, err
		}
	}
	if sc.AllowVolumeExpansion == nil || !*sc.AllowVolumeExpansion {
		return dataVolumeIssue{reason: StorageClassNotExpandableReason, warn: true,
			message: fmt.Sprintf("Cannot expand PVC %s: StorageClass %s does not allow volume expansion", pvc.Name, scName)}, false, nil
	}
	return dataVolumeIssue{}, true, nil
}

// describeDataVolumeResize classifies a PVC whose capacity is below its requested size.
func describeDataVolumeResize(pvc *corev1.PersistentVolumeClaim, desired resource.Quantity) dataVolumeIssue {
	capacity := pvc.Status.Capacity[corev1.ResourceStorage]
	var failures, progress []string
	for _, c := range pvc.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		detail := string(c.Type)
		if c.Message != "" {
			detail += ": " + c.Message
		}
		switch c.Type {
		case pvcControllerResizeError, pvcNodeResizeError:
			failures = append(failures, detail)
		case corev1.PersistentVolumeClaimFileSystemResizePending:
			progress = append(progress, detail+" (the broker pod must be restarted to finish the expansion)")
		case corev1.PersistentVolumeClaimResizing:
			progress = append(progress, detail)
		}
	}
	for name, s := range pvc.Status.AllocatedResourceStatuses {
		if name != corev1.ResourceStorage {
			continue
		}
		switch s {
		case pvcControllerResizeInfeasible, pvcNodeResizeInfeasible, pvcControllerResizeFailed, pvcNodeResizeFailed:
			failures = append(failures, string(s))
		default:
			progress = append(progress, string(s))
		}
	}
	if len(failures) > 0 {
		return dataVolumeIssue{reason: VolumeExpansionFailedReason, warn: true,
			message: fmt.Sprintf("Expansion of PVC %s to %s failed (capacity %s): %s", pvc.Name, desired.String(), capacity.String(), strings.Join(failures, "; "))}
	}
	msg := fmt.Sprintf("Expansion of PVC %s to %s in progress (capacity %s)", pvc.Name, desired.String(), capacity.String())
	if len(progress) > 0 {
		msg += ": " + strings.Join(progress, "; ")
	}
	return dataVolumeIssue{reason: VolumeExpansionInProgressReason, message: msg}
}

// setDataVolumesCondition sets DataVolumesReady from the issues of one pass, writing the status
// and emitting events only when the condition changes.
func (r *PubSubPlusEventBrokerReconciler) setDataVolumesCondition(ctx context.Context, m *eventbrokerv1beta1.PubSubPlusEventBroker, managedVolumes int, issues []dataVolumeIssue, messagingCapacities map[string]resource.Quantity) {
	log := ctrllog.FromContext(ctx)
	status := metav1.ConditionTrue
	reason := ConditionReason(AllVolumesAtDesiredSizeReason)
	message := "All operator-managed data volumes are at their desired size"
	if managedVolumes == 0 && len(issues) == 0 {
		message = "No operator-managed data volumes"
	}
	if len(issues) > 0 {
		sort.SliceStable(issues, func(i, j int) bool {
			return dataVolumeIssueSeverity(issues[i].reason) > dataVolumeIssueSeverity(issues[j].reason)
		})
		status = metav1.ConditionFalse
		reason = issues[0].reason
		messages := make([]string, len(issues))
		for i, issue := range issues {
			messages[i] = issue.message
		}
		message = strings.Join(messages, "; ")
	}

	spoolMB := effectiveMaxSpoolUsageMB(m)
	spoolBytes := resource.NewQuantity(int64(spoolMB)*1024*1024, resource.BinarySI)
	var spoolWarnings []string
	for claimName, capacity := range messagingCapacities {
		if spoolBytes.Cmp(capacity) > 0 {
			msg := fmt.Sprintf("Broker max spool usage of %d MB exceeds the capacity %s of PVC %s", spoolMB, capacity.String(), claimName)
			log.Info(msg)
			spoolWarnings = append(spoolWarnings, msg)
		}
	}
	sort.Strings(spoolWarnings)

	existing := meta.FindStatusCondition(m.Status.Conditions, DataVolumesReadyCondition)
	if existing != nil && existing.Status == status && existing.Reason == string(reason) && existing.Message == message {
		log.V(1).Info("DataVolumesReady condition unchanged", "status", status, "reason", reason)
		return
	}
	log.Info("Updating DataVolumesReady condition", "status", status, "reason", reason, "message", message)
	for _, issue := range issues {
		if issue.warn {
			r.Recorder.Event(m, corev1.EventTypeWarning, string(issue.reason), issue.message)
		}
	}
	// Expanding the volume does not raise the broker spool quota, which is set separately
	if status == metav1.ConditionTrue && existing != nil && existing.Status != metav1.ConditionTrue && existing.Reason == VolumeExpansionInProgressReason {
		r.Recorder.Event(m, corev1.EventTypeNormal, "DataVolumeExpanded", fmt.Sprintf(
			"Data volumes expanded; the broker spool quota is unchanged at %d MB, raise spec.systemScaling.maxSpoolUsage to use the additional space (restarts the broker pods)", spoolMB))
	}
	for _, msg := range spoolWarnings {
		r.Recorder.Event(m, corev1.EventTypeWarning, "SpoolExceedsDataVolume", msg)
	}
	if err := r.SetCondition(ctx, log, m, DataVolumesReadyCondition, status, reason, message); err == nil {
		meta.SetStatusCondition(&m.Status.Conditions, metav1.Condition{Type: DataVolumesReadyCondition, Status: status, Reason: string(reason), Message: message})
	}
}

// dataVolumeNeedsRestart reports whether the data volume of pod has been expanded by the
// storage backend and waits for a pod restart to resize the file system.
func (r *PubSubPlusEventBrokerReconciler) dataVolumeNeedsRestart(ctx context.Context, pod *corev1.Pod) (bool, error) {
	claimName := ""
	for _, v := range pod.Spec.Volumes {
		if v.Name == dataVolumeName && v.PersistentVolumeClaim != nil {
			claimName = v.PersistentVolumeClaim.ClaimName
			break
		}
	}
	if claimName == "" {
		return false, nil
	}
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.Get(ctx, types.NamespacedName{Name: claimName, Namespace: pod.Namespace}, pvc); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	for _, c := range pvc.Status.Conditions {
		if c.Type == corev1.PersistentVolumeClaimFileSystemResizePending && c.Status == corev1.ConditionTrue {
			ctrllog.FromContext(ctx).Info("Data volume waits for a pod restart to finish file system expansion", "Pod.Name", pod.Name, "PersistentVolumeClaim.Name", claimName)
			return true, nil
		}
	}
	return false, nil
}
