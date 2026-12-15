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
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/gob"
	"encoding/json"
	"fmt"
	"hash/crc64"
	"strconv"

	eventbrokerv1beta1 "github.com/SolaceProducts/pubsubplus-operator/api/v1beta1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
)

var (
	//go:embed brokerscripts configs
	scripts embed.FS
)

// Returns the broker pod in the specified role
func (r *PubSubPlusEventBrokerReconciler) getBrokerPod(ctx context.Context, m *eventbrokerv1beta1.PubSubPlusEventBroker, brokerRole BrokerRole) (*corev1.Pod, error) {
	// List the pods for this pubsubpluseventbroker
	podList := &corev1.PodList{}
	listOpts := []client.ListOption{
		client.InNamespace(m.Namespace),
		client.MatchingLabels(getBrokerPodSelector(m.Name, brokerRole)),
	}
	if err := r.List(ctx, podList, listOpts...); err != nil {
		return nil, err
	}
	if podList != nil && len(podList.Items) == 1 {
		return &podList.Items[0], nil
	}
	return nil, fmt.Errorf("filtered broker pod list for broker role %d didn't return exactly one pod", brokerRole)
}

// Returns a hash of the TLS secret contents plus its resourceVersion (kept only for upgrade compatibility, see tlsSecretUpToDate).
func (r *PubSubPlusEventBrokerReconciler) tlsSecretHash(ctx context.Context, m *eventbrokerv1beta1.PubSubPlusEventBroker) (contentHash string, resourceVersion string) {
	if !m.Spec.BrokerTLS.Enabled || m.Spec.BrokerTLS.ServerTLsConfigSecret == "" {
		return "", ""
	}
	foundSecret := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Name: m.Spec.BrokerTLS.ServerTLsConfigSecret, Namespace: m.Namespace}, foundSecret)
	if err != nil {
		return "", ""
	}
	return secretDataHash(foundSecret), foundSecret.ResourceVersion
}

func secretDataHash(secret *corev1.Secret) string {
	serialized, err := json.Marshal(secret.Data)
	if err != nil {
		return ""
	}
	salted := fmt.Sprintf("%s/%s|%s", secret.Namespace, secret.Name, serialized)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(salted)))
}

func tlsSecretUpToDate(recorded string, expectedTlsSecretHash string, legacyResourceVersion string) bool {
	if expectedTlsSecretHash == "" {
		return true
	}
	return recorded == expectedTlsSecretHash ||
		(legacyResourceVersion != "" && recorded == legacyResourceVersion)
}

func needsTlsAnnotationMigration(recorded string, contentHash string, currentResourceVersion string) bool {
	return contentHash != "" && recorded != "" && recorded != contentHash && recorded == currentResourceVersion
}

func needsSpecAnnotationMigration(recorded string, specHash string, legacySpecHash string) bool {
	return legacySpecHash != "" && legacySpecHash != specHash && recorded == legacySpecHash
}

// migrateAnnotations rewrites legacy-format signature annotations to their current format and
// reports which ones were changed.
func migrateAnnotations(annotations map[string]string, contentHash string, tlsResourceVersion string, specHash string, legacySpecHash string) []string {
	var migrated []string
	if annotations == nil {
		return nil
	}
	if needsTlsAnnotationMigration(annotations[tlsSecretSignatureAnnotationName], contentHash, tlsResourceVersion) {
		annotations[tlsSecretSignatureAnnotationName] = contentHash
		migrated = append(migrated, tlsSecretSignatureAnnotationName)
	}
	if needsSpecAnnotationMigration(annotations[brokerSpecSignatureAnnotationName], specHash, legacySpecHash) {
		annotations[brokerSpecSignatureAnnotationName] = specHash
		migrated = append(migrated, brokerSpecSignatureAnnotationName)
	}
	return migrated
}

// migrateLegacyAnnotations rewrites signature annotations recorded by older operator versions on
// the StatefulSet pod templates and broker pods in place, while they provably reflect the current
// state, so that the format change alone does not restart the brokers:
// a TLS annotation holding the current secret resourceVersion becomes the content hash, and a
// spec annotation holding legacyBrokerSpecHash of the current spec becomes brokerSpecHash.
func (r *PubSubPlusEventBrokerReconciler) migrateLegacyAnnotations(ctx context.Context, m *eventbrokerv1beta1.PubSubPlusEventBroker, stss []*appsv1.StatefulSet, contentHash string, tlsResourceVersion string, specHash string, legacySpecHash string) error {
	log := ctrllog.FromContext(ctx)
	if contentHash == "" && (legacySpecHash == "" || legacySpecHash == specHash) {
		return nil
	}
	for _, sts := range stss {
		if sts == nil {
			continue
		}
		if migrated := migrateAnnotations(sts.Spec.Template.ObjectMeta.Annotations, contentHash, tlsResourceVersion, specHash, legacySpecHash); len(migrated) > 0 {
			log.Info("Migrating legacy signature annotations on StatefulSet pod template", "StatefulSet.Name", sts.Name, "annotations", migrated)
			if err := r.Update(ctx, sts); err != nil {
				return err
			}
		}
	}
	podList := &corev1.PodList{}
	listOpts := []client.ListOption{
		client.InNamespace(m.Namespace),
		client.MatchingLabels(getDiscoveryServiceSelector(m.Name)),
	}
	if err := r.List(ctx, podList, listOpts...); err != nil {
		return err
	}
	for i := range podList.Items {
		pod := &podList.Items[i]
		if migrated := migrateAnnotations(pod.ObjectMeta.Annotations, contentHash, tlsResourceVersion, specHash, legacySpecHash); len(migrated) > 0 {
			log.Info("Migrating legacy signature annotations on broker pod", "Pod.Name", pod.Name, "annotations", migrated)
			if err := r.Update(ctx, pod); err != nil {
				return err
			}
		}
	}
	return nil
}

// brokerSpecHash is the signature of the spec parts that affect the StatefulSet / broker Pods.
// Storage sizes only contribute whether the node uses ephemeral or persistent storage: size
// changes are applied by expanding the data volumes, not by restarting the pods.
func brokerSpecHash(s eventbrokerv1beta1.EventBrokerSpec) string {
	normalized := s.DeepCopy()
	normalized.Storage.MessagingNodeStorageSize = normalizeStorageSizeForHash(normalized.Storage.MessagingNodeStorageSize)
	normalized.Storage.MonitorNodeStorageSize = normalizeStorageSizeForHash(normalized.Storage.MonitorNodeStorageSize)
	return legacyBrokerSpecHash(*normalized)
}

func normalizeStorageSizeForHash(size string) string {
	if size == "0" {
		return "0"
	}
	return "persistent"
}

// legacyBrokerSpecHash is the spec signature recorded by operator versions that restarted the
// pods on storage size changes; its output must not change.
func legacyBrokerSpecHash(s eventbrokerv1beta1.EventBrokerSpec) string {
	brokerSpecSubset := s.DeepCopy()
	// Mask anything that is not relevant to the StatefulSet / broker Pods
	brokerSpecSubset.Monitoring = eventbrokerv1beta1.Monitoring{}
	brokerSpecSubset.Service.Annotations = nil
	brokerSpecSubset.Service.ServiceType = corev1.ServiceTypeLoadBalancer       // cannot use nil, setting it a constant value
	brokerSpecSubset.Redundancy = false                                         // change of redundancy is not supported for now
	brokerSpecSubset.ServiceAccount = eventbrokerv1beta1.BrokerServiceAccount{} // change of SA is not supported
	brokerSpecSubset.AdminCredentialsSecret = ""
	brokerSpecSubset.PreSharedAuthKeySecret = ""
	brokerSpecSubset.PodDisruptionBudgetForHA = false // does not affect the statefulset/pod
	return hash(brokerSpecSubset.String())
}

func monitoringSpecHash(s eventbrokerv1beta1.EventBrokerSpec) string {
	brokerSpecSubset := s.DeepCopy()
	return hash(brokerSpecSubset.Monitoring.String())
}

func brokerServiceHash(s eventbrokerv1beta1.EventBrokerSpec) string {
	brokerServiceSubset := s.Service.DeepCopy()
	return hash(brokerServiceSubset.String())
}

func brokerServiceOutdated(service *corev1.Service, expectedBrokerServiceHash string) bool {
	result := service.ObjectMeta.Annotations[brokerServiceSignatureAnnotationName] != expectedBrokerServiceHash
	return result
}

// brokerSignatures holds the expected signature annotation values of the broker pods.
type brokerSignatures struct {
	// SpecHash is brokerSpecHash of the current spec
	SpecHash string
	// LegacySpecHash is legacyBrokerSpecHash of the current spec, also accepted as up to date
	LegacySpecHash string
	// TlsSecretHash is the TLS secret content hash, empty if TLS is not checked
	TlsSecretHash string
	// TlsSecretResourceVersion is the TLS secret resourceVersion, also accepted as up to date
	TlsSecretResourceVersion string
}

func (r *PubSubPlusEventBrokerReconciler) currentBrokerSignatures(ctx context.Context, m *eventbrokerv1beta1.PubSubPlusEventBroker) brokerSignatures {
	tlsHash, tlsResourceVersion := r.tlsSecretHash(ctx, m)
	return brokerSignatures{
		SpecHash:                 brokerSpecHash(m.Spec),
		LegacySpecHash:           legacyBrokerSpecHash(m.Spec),
		TlsSecretHash:            tlsHash,
		TlsSecretResourceVersion: tlsResourceVersion,
	}
}

const (
	outdatedReasonBrokerSpecChanged = "brokerSpecChanged"
	outdatedReasonTlsSecretChanged  = "tlsSecretChanged"
)

// outdatedReason returns "" if the annotations match the expected signatures, otherwise why not.
func outdatedReason(annotations map[string]string, expected brokerSignatures) string {
	recordedSpec := annotations[brokerSpecSignatureAnnotationName]
	if recordedSpec != expected.SpecHash && (expected.LegacySpecHash == "" || recordedSpec != expected.LegacySpecHash) {
		return outdatedReasonBrokerSpecChanged
	}
	if !tlsSecretUpToDate(annotations[tlsSecretSignatureAnnotationName], expected.TlsSecretHash, expected.TlsSecretResourceVersion) {
		return outdatedReasonTlsSecretChanged
	}
	return ""
}

func brokerStsOutdatedReason(sts *appsv1.StatefulSet, expected brokerSignatures) string {
	return outdatedReason(sts.Spec.Template.ObjectMeta.Annotations, expected)
}

func brokerPodOutdatedReason(pod *corev1.Pod, expected brokerSignatures) string {
	return outdatedReason(pod.ObjectMeta.Annotations, expected)
}

func brokerStsOutdated(sts *appsv1.StatefulSet, expected brokerSignatures) bool {
	return brokerStsOutdatedReason(sts, expected) != ""
}

func brokerPodOutdated(pod *corev1.Pod, expected brokerSignatures) bool {
	return brokerPodOutdatedReason(pod, expected) != ""
}

func brokerMonitoringOutdated(monitoring *appsv1.Deployment, expectedMonitoringSpecHash string) bool {
	return monitoring.ObjectMeta.Annotations[monitoringSpecSignatureAnnotationName] != expectedMonitoringSpecHash
}

func convertToByteArray(e any) []byte {
	var network bytes.Buffer        // Stand-in for a network connection
	enc := gob.NewEncoder(&network) // Will write to network.
	err := enc.Encode(e)
	if err != nil {
		return nil
	}
	return network.Bytes()
}

func hash(s any) string {
	crc64Table := crc64.MakeTable(crc64.ECMA)
	return strconv.FormatUint(crc64.Checksum(convertToByteArray(s), crc64Table), 16)
}

func parseScalingParameterWithUnKnownFieldsToMap(scalingParameter *eventbrokerv1beta1.SystemScaling) map[string]interface{} {
	var scalingParamMap map[string]interface{}
	marshalScalingParameter, _ := json.Marshal(scalingParameter)
	json.Unmarshal(marshalScalingParameter, &scalingParamMap)
	return scalingParamMap
}
