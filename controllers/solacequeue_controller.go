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
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	eventbrokerv1beta1 "github.com/SolaceProducts/pubsubplus-operator/api/v1beta1"
)

const (
	solaceQueueFinalizer       = "pubsubplus.solace.com/queue-protection"
	defaultQueueResyncInterval = 1 * time.Minute
	queueReadyCondition        = "Ready"
	defaultSempTlsPort         = 1943
	defaultSempPort            = 8080
)

// QueueReconciler reconciles a Queue object
type QueueReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
	// Broker serving Queues no QueueSelector claims, from
	// SOLACE_QUEUE_DEFAULT_BROKER ("namespace/name"). If empty, a single
	// PubSubPlusEventBroker in the watched namespaces is auto-discovered.
	Broker types.NamespacedName
	// ResyncInterval is the drift-detection period, from
	// SOLACE_QUEUE_RESYNC_INTERVAL; zero falls back to the default.
	ResyncInterval time.Duration
}

func (r *QueueReconciler) resyncInterval() time.Duration {
	if r.ResyncInterval > 0 {
		return r.ResyncInterval
	}
	return defaultQueueResyncInterval
}

// errNoBrokerFound marks the absence of any matching broker deployment; the
// finalizer treats it like a deleted broker.
var errNoBrokerFound = errors.New("no PubSubPlusEventBroker found")

//+kubebuilder:rbac:groups=pubsubplus.solace.com,resources=queues,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=pubsubplus.solace.com,resources=queues/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=pubsubplus.solace.com,resources=queues/finalizers,verbs=update
//+kubebuilder:rbac:groups=pubsubplus.solace.com,resources=queueselectors,verbs=get;list;watch

func (r *QueueReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	queue := &eventbrokerv1beta1.Queue{}
	if err := r.Get(ctx, req.NamespacedName, queue); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !queue.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, queue)
	}

	if !controllerutil.ContainsFinalizer(queue, solaceQueueFinalizer) {
		controllerutil.AddFinalizer(queue, solaceQueueFinalizer)
		if err := r.Update(ctx, queue); err != nil {
			return ctrl.Result{}, err
		}
	}

	result, reconcileErr := r.syncQueue(ctx, queue)
	if reconcileErr != nil {
		meta.SetStatusCondition(&queue.Status.Conditions, metav1.Condition{
			Type:    queueReadyCondition,
			Status:  metav1.ConditionFalse,
			Reason:  "Error",
			Message: reconcileErr.Error(),
		})
	}
	if err := r.Status().Update(ctx, queue); err != nil {
		if reconcileErr == nil {
			return ctrl.Result{}, err
		}
		log.FromContext(ctx).Error(err, "Failed to update Queue status")
	}
	return result, reconcileErr
}

// queueReclaimPolicy defaults an empty policy to delete (a fake client in tests skips CRD defaulting).
func queueReclaimPolicy(queue *eventbrokerv1beta1.Queue) eventbrokerv1beta1.QueueReclaimPolicy {
	if queue.Spec.ReclaimPolicy == "" {
		return eventbrokerv1beta1.QueueReclaimDelete
	}
	return queue.Spec.ReclaimPolicy
}

// brokerQueueName is the name of the queue on the broker.
func brokerQueueName(queue *eventbrokerv1beta1.Queue) string {
	if queue.Spec.QueueName != "" {
		return queue.Spec.QueueName
	}
	return queue.Name
}

func (r *QueueReconciler) syncQueue(ctx context.Context, queue *eventbrokerv1beta1.Queue) (ctrl.Result, error) {
	sempClient, err := r.sempClientForBroker(ctx, queue.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}

	desiredName := brokerQueueName(queue)
	if err := sempClient.PutQueue(ctx, queue.Spec.VpnName, desiredName, queueAttributes(queue.Spec)); err != nil {
		r.Recorder.Event(queue, corev1.EventTypeWarning, "QueueSyncFailed",
			fmt.Sprintf("Failed to configure queue %s: %s", desiredName, err))
		return ctrl.Result{}, fmt.Errorf("queue %s: %w", desiredName, err)
	}
	if err := r.reconcileSubscriptions(ctx, sempClient, queue.Spec.VpnName, desiredName, queue.Spec.Subscriptions); err != nil {
		return ctrl.Result{}, fmt.Errorf("queue %s: %w", desiredName, err)
	}

	// A renamed queue leaves the previously managed one behind — delete it, unless retained.
	if queue.Status.QueueName != "" && queue.Status.QueueName != desiredName {
		if queueReclaimPolicy(queue) != eventbrokerv1beta1.QueueReclaimDelete {
			r.Recorder.Event(queue, corev1.EventTypeNormal, "QueueRetained",
				fmt.Sprintf("Retained previously managed queue %s (renamed to %s)", queue.Status.QueueName, desiredName))
		} else {
			if err := sempClient.DeleteQueue(ctx, queue.Spec.VpnName, queue.Status.QueueName); err != nil {
				return ctrl.Result{}, fmt.Errorf("deleting renamed queue %s: %w", queue.Status.QueueName, err)
			}
			r.Recorder.Event(queue, corev1.EventTypeNormal, "QueueDeleted",
				fmt.Sprintf("Deleted queue %s (renamed to %s)", queue.Status.QueueName, desiredName))
		}
	}

	queue.Status.QueueName = desiredName
	meta.SetStatusCondition(&queue.Status.Conditions, metav1.Condition{
		Type:    queueReadyCondition,
		Status:  metav1.ConditionTrue,
		Reason:  "QueueInSync",
		Message: fmt.Sprintf("Queue %s configured on the broker", desiredName),
	})
	return ctrl.Result{RequeueAfter: r.resyncInterval()}, nil
}

func (r *QueueReconciler) reconcileSubscriptions(ctx context.Context, sempClient *SempClient, msgVpn string, queueName string, desired []string) error {
	existing, err := sempClient.ListQueueSubscriptions(ctx, msgVpn, queueName)
	if err != nil {
		return err
	}
	existingSet := make(map[string]bool, len(existing))
	for _, topic := range existing {
		existingSet[topic] = true
	}
	desiredSet := make(map[string]bool, len(desired))
	for _, topic := range desired {
		desiredSet[topic] = true
		if !existingSet[topic] {
			if err := sempClient.CreateQueueSubscription(ctx, msgVpn, queueName, topic); err != nil {
				return fmt.Errorf("adding subscription %q: %w", topic, err)
			}
		}
	}
	for _, topic := range existing {
		if !desiredSet[topic] {
			if err := sempClient.DeleteQueueSubscription(ctx, msgVpn, queueName, topic); err != nil {
				return fmt.Errorf("removing subscription %q: %w", topic, err)
			}
		}
	}
	return nil
}

// finalize deletes the managed queue from the broker before releasing the
// resource. If the broker deployment is already gone, itself terminating, or
// its namespace is terminating (deleting a namespace holding broker and
// queues tears down both), the queue dies with the broker and the finalizer
// is released without SEMP calls.
func (r *QueueReconciler) finalize(ctx context.Context, queue *eventbrokerv1beta1.Queue) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(queue, solaceQueueFinalizer) {
		return ctrl.Result{}, nil
	}
	// retain: orphan the queue on purpose, same as a gone broker, without resolving it first.
	if queueReclaimPolicy(queue) != eventbrokerv1beta1.QueueReclaimDelete {
		r.Recorder.Event(queue, corev1.EventTypeNormal, "QueueRetained",
			fmt.Sprintf("Retained queue %s on the broker (reclaimPolicy: retain)", brokerQueueName(queue)))
		log.FromContext(ctx).Info("Retained queue on the broker, releasing Queue")
		controllerutil.RemoveFinalizer(queue, solaceQueueFinalizer)
		return ctrl.Result{}, r.Update(ctx, queue)
	}
	sempClient, err := r.deletionSempClient(ctx, queue)
	if err != nil {
		return ctrl.Result{}, err
	}
	if sempClient != nil {
		names := map[string]bool{brokerQueueName(queue): true}
		if queue.Status.QueueName != "" {
			names[queue.Status.QueueName] = true
		}
		for name := range names {
			if err := sempClient.DeleteQueue(ctx, queue.Spec.VpnName, name); err != nil {
				return ctrl.Result{}, fmt.Errorf("deleting queue %s: %w", name, err)
			}
		}
	}
	controllerutil.RemoveFinalizer(queue, solaceQueueFinalizer)
	return ctrl.Result{}, r.Update(ctx, queue)
}

// deletionSempClient resolves the SEMP client for the queue's deletion, or
// nil (without error) when the broker can no longer serve it.
func (r *QueueReconciler) deletionSempClient(ctx context.Context, queue *eventbrokerv1beta1.Queue) (*SempClient, error) {
	logger := log.FromContext(ctx)
	brokerRef, err := r.resolveBroker(ctx, queue.Namespace)
	if apierrors.IsNotFound(err) || errors.Is(err, errNoBrokerFound) {
		logger.Info("Broker deployment not found, releasing Queue without SEMP cleanup")
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	eventBroker := &eventbrokerv1beta1.PubSubPlusEventBroker{}
	if err := r.Get(ctx, brokerRef, eventBroker); err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("Broker deployment not found, releasing Queue without SEMP cleanup")
			return nil, nil
		}
		return nil, err
	}
	if !eventBroker.DeletionTimestamp.IsZero() {
		logger.Info("Broker deployment is terminating, releasing Queue without SEMP cleanup")
		return nil, nil
	}
	namespace := &corev1.Namespace{}
	if err := r.Get(ctx, types.NamespacedName{Name: brokerRef.Namespace}, namespace); err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("Broker namespace not found, releasing Queue without SEMP cleanup")
			return nil, nil
		}
		return nil, err
	}
	if !namespace.DeletionTimestamp.IsZero() {
		logger.Info("Broker namespace is terminating, releasing Queue without SEMP cleanup")
		return nil, nil
	}
	sempClient, err := r.sempClientFor(ctx, eventBroker)
	if apierrors.IsNotFound(err) {
		logger.Info("Broker admin access already gone, releasing Queue without SEMP cleanup")
		return nil, nil
	}
	return sempClient, err
}

// resolveBroker returns the broker deployment serving the given queue. A
// QueueSelector matching the queue's namespace wins; without one the operator
// default (SOLACE_QUEUE_DEFAULT_BROKER) applies, else a single deployed
// PubSubPlusEventBroker is expected.
func (r *QueueReconciler) resolveBroker(ctx context.Context, queueNamespace string) (types.NamespacedName, error) {
	if broker, found, err := r.brokerFromSelectors(ctx, queueNamespace); err != nil || found {
		return broker, err
	}
	if r.Broker.Name != "" && r.Broker.Namespace != "" {
		return r.Broker, nil
	}
	brokerList := &eventbrokerv1beta1.PubSubPlusEventBrokerList{}
	if err := r.List(ctx, brokerList); err != nil {
		return types.NamespacedName{}, err
	}
	var matches []types.NamespacedName
	for _, eventBroker := range brokerList.Items {
		if r.Broker.Name == "" || eventBroker.Name == r.Broker.Name {
			matches = append(matches, types.NamespacedName{Name: eventBroker.Name, Namespace: eventBroker.Namespace})
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		if r.Broker.Name != "" {
			return types.NamespacedName{}, fmt.Errorf("%w matching name %s", errNoBrokerFound, r.Broker.Name)
		}
		return types.NamespacedName{}, errNoBrokerFound
	default:
		return types.NamespacedName{}, fmt.Errorf("%d PubSubPlusEventBrokers found (%v), set SOLACE_QUEUE_DEFAULT_BROKER to namespace/name", len(matches), matches)
	}
}

// brokerFromSelectors resolves the queue's broker via the QueueSelector
// resources. A selector without namespaceSelector matches only its own
// namespace. Selectors agreeing on one broker are fine; disagreeing ones make
// the queue unassignable until the overlap is fixed.
func (r *QueueReconciler) brokerFromSelectors(ctx context.Context, queueNamespace string) (types.NamespacedName, bool, error) {
	selectorList := &eventbrokerv1beta1.QueueSelectorList{}
	if err := r.List(ctx, selectorList); err != nil {
		return types.NamespacedName{}, false, err
	}
	var namespaceLabels labels.Set
	brokers := map[types.NamespacedName][]string{}
	for i := range selectorList.Items {
		selector := &selectorList.Items[i]
		if selector.Spec.NamespaceSelector == nil {
			if selector.Namespace != queueNamespace {
				continue
			}
		} else {
			if namespaceLabels == nil {
				namespace := &corev1.Namespace{}
				if err := r.Get(ctx, types.NamespacedName{Name: queueNamespace}, namespace); err != nil {
					return types.NamespacedName{}, false, err
				}
				namespaceLabels = namespace.Labels
			}
			labelSelector, err := metav1.LabelSelectorAsSelector(selector.Spec.NamespaceSelector)
			if err != nil {
				return types.NamespacedName{}, false, fmt.Errorf("QueueSelector %s/%s: %w", selector.Namespace, selector.Name, err)
			}
			if !labelSelector.Matches(namespaceLabels) {
				continue
			}
		}
		broker, err := r.selectorBroker(ctx, selector)
		if err != nil {
			return types.NamespacedName{}, false, err
		}
		brokers[broker] = append(brokers[broker], selector.Namespace+"/"+selector.Name)
	}
	if len(brokers) > 1 {
		var claims []string
		for broker, selectors := range brokers {
			claims = append(claims, fmt.Sprintf("%s (via %v)", broker, selectors))
		}
		return types.NamespacedName{}, false, fmt.Errorf("QueueSelectors assign this namespace to %d different brokers: %v", len(brokers), claims)
	}
	for broker := range brokers {
		return broker, true, nil
	}
	return types.NamespacedName{}, false, nil
}

// selectorBroker resolves the broker a QueueSelector routes to: its
// eventBrokerRef, or the single PubSubPlusEventBroker in its namespace.
func (r *QueueReconciler) selectorBroker(ctx context.Context, selector *eventbrokerv1beta1.QueueSelector) (types.NamespacedName, error) {
	if selector.Spec.EventBrokerRef != "" {
		ref := types.NamespacedName{Namespace: selector.Namespace, Name: selector.Spec.EventBrokerRef}
		if err := r.Get(ctx, ref, &eventbrokerv1beta1.PubSubPlusEventBroker{}); err != nil {
			return types.NamespacedName{}, fmt.Errorf("QueueSelector %s/%s eventBrokerRef: %w", selector.Namespace, selector.Name, err)
		}
		return ref, nil
	}
	brokerList := &eventbrokerv1beta1.PubSubPlusEventBrokerList{}
	if err := r.List(ctx, brokerList, client.InNamespace(selector.Namespace)); err != nil {
		return types.NamespacedName{}, err
	}
	switch len(brokerList.Items) {
	case 1:
		return types.NamespacedName{Namespace: selector.Namespace, Name: brokerList.Items[0].Name}, nil
	case 0:
		return types.NamespacedName{}, fmt.Errorf("QueueSelector %s/%s: %w in its namespace", selector.Namespace, selector.Name, errNoBrokerFound)
	default:
		return types.NamespacedName{}, fmt.Errorf("QueueSelector %s/%s: %d brokers in its namespace, set eventBrokerRef", selector.Namespace, selector.Name, len(brokerList.Items))
	}
}

// sempClientForBroker resolves the broker service and admin credentials into
// a SEMP client. Queue configuration is config-synced between HA mates, so
// one call to the active mate (via the broker service) is sufficient. TLS
// verification is skipped: the in-cluster service DNS name is not covered by
// the broker server certificate.
func (r *QueueReconciler) sempClientForBroker(ctx context.Context, queueNamespace string) (*SempClient, error) {
	brokerRef, err := r.resolveBroker(ctx, queueNamespace)
	if err != nil {
		return nil, err
	}
	eventBroker := &eventbrokerv1beta1.PubSubPlusEventBroker{}
	if err := r.Get(ctx, brokerRef, eventBroker); err != nil {
		return nil, err
	}
	return r.sempClientFor(ctx, eventBroker)
}

func (r *QueueReconciler) sempClientFor(ctx context.Context, eventBroker *eventbrokerv1beta1.PubSubPlusEventBroker) (*SempClient, error) {
	adminSecretName := eventBroker.Spec.AdminCredentialsSecret
	if adminSecretName == "" {
		adminSecretName = getObjectName("AdminCredentialsSecret", eventBroker.Name)
	}
	adminSecret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: adminSecretName, Namespace: eventBroker.Namespace}, adminSecret); err != nil {
		return nil, err
	}
	adminPassword, ok := adminSecret.Data[secretKeyName]
	if !ok {
		return nil, fmt.Errorf("secret %s is missing key %s", adminSecretName, secretKeyName)
	}

	serviceName := getObjectName("BrokerService", eventBroker.Name)
	brokerService := &corev1.Service{}
	if err := r.Get(ctx, types.NamespacedName{Name: serviceName, Namespace: eventBroker.Namespace}, brokerService); err != nil {
		brokerService = nil
	}
	baseURL := sempBaseURL(eventBroker, brokerService)
	return NewSempClient(baseURL, "admin", string(adminPassword), true), nil
}

// sempBaseURL addresses SEMP via the broker service: TLS SEMP when the
// broker has TLS enabled, plain SEMP otherwise. The port comes from the
// service when it is available, else the broker default.
func sempBaseURL(eventBroker *eventbrokerv1beta1.PubSubPlusEventBroker, brokerService *corev1.Service) string {
	scheme, portName, sempPort := "http", tcpSempPortName, int32(defaultSempPort)
	if eventBroker.Spec.BrokerTLS.Enabled {
		scheme, portName, sempPort = "https", tlsSempPortName, int32(defaultSempTlsPort)
	}
	if brokerService != nil {
		for _, port := range brokerService.Spec.Ports {
			if port.Name == portName {
				sempPort = port.Port
			}
		}
	}
	serviceName := getObjectName("BrokerService", eventBroker.Name)
	return fmt.Sprintf("%s://%s.%s.svc:%d", scheme, serviceName, eventBroker.Namespace, sempPort)
}

// queueAttributes maps the Queue spec to the SEMPv2 queue attributes,
// including the opinionated fixed platform settings.
func queueAttributes(spec eventbrokerv1beta1.QueueSpec) map[string]interface{} {
	return map[string]interface{}{
		"accessType":                              stringOrDefault(spec.AccessType, "non-exclusive"),
		"consumerAckPropagationEnabled":           true,
		"deadMsgQueue":                            stringOrDefault(spec.DeadMessageQueue, "#nodmq"),
		"deliveryCountEnabled":                    false,
		"deliveryDelay":                           0,
		"ingressEnabled":                          boolOrDefault(spec.IngressEnabled, true),
		"egressEnabled":                           boolOrDefault(spec.EgressEnabled, true),
		"eventBindCountThreshold":                 map[string]interface{}{"clearPercent": 60, "setPercent": 80},
		"eventMsgSpoolUsageThreshold":             map[string]interface{}{"clearPercent": 18, "setPercent": 25},
		"eventRejectLowPriorityMsgLimitThreshold": map[string]interface{}{"clearPercent": 60, "setPercent": 80},
		"maxBindCount":                            int64OrDefault(spec.MaxBindCount, 1000),
		"maxDeliveredUnackedMsgsPerFlow":          int64OrDefault(spec.MaxDeliveredUnackedMsgsPerFlow, 10000),
		"maxMsgSize":                              int64OrDefault(spec.MaxMessageSizeMegabytes, 10) * 1000000,
		"maxMsgSpoolUsage":                        int64OrDefault(spec.MaxQueueSizeMegabytes, 1000),
		"maxRedeliveryCount":                      int64OrDefault(spec.MaxRedeliveryCount, 0),
		"redeliveryEnabled":                       true,
		"redeliveryDelayEnabled":                  boolOrDefault(spec.RedeliveryDelayEnabled, false),
		"redeliveryDelayInitialInterval":          int64OrDefault(spec.RedeliveryDelayInitialIntervalMilliseconds, 5000),
		"redeliveryDelayMaxInterval":              int64OrDefault(spec.RedeliveryDelayMaxIntervalMilliseconds, 5000),
		"redeliveryDelayMultiplier":               int64OrDefault(spec.RedeliveryDelayMultiplier, 100),
		"maxTtl":                                  int64OrDefault(spec.MaxTtlSeconds, 0),
		"respectTtlEnabled":                       true,
		"owner":                                   spec.User,
		"partitionCount":                          int64OrDefault(spec.PartitionCount, 0),
		"partitionRebalanceDelay":                 int64OrDefault(spec.PartitionRebalanceDelaySeconds, 5),
		"partitionRebalanceMaxHandoffTime":        int64OrDefault(spec.PartitionRebalanceMaxHandoffTimeSeconds, 3),
		"permission":                              "no-access",
		"rejectLowPriorityMsgEnabled":             false,
		"rejectLowPriorityMsgLimit":               0,
		"rejectMsgToSenderOnDiscardBehavior":      stringOrDefault(spec.RejectMsgToSenderOnDiscardBehavior, "never"),
		"respectMsgPriorityEnabled":               false,
	}
}

func boolOrDefault(value *bool, fallback bool) bool {
	if value == nil {
		return fallback
	}
	return *value
}

func int64OrDefault(value *int64, fallback int64) int64 {
	if value == nil {
		return fallback
	}
	return *value
}

func stringOrDefault(value string, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// SetupWithManager sets up the controller with the Manager.
func (r *QueueReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&eventbrokerv1beta1.Queue{}).
		Watches(&eventbrokerv1beta1.QueueSelector{},
			handler.EnqueueRequestsFromMapFunc(r.allQueues)).
		// A disappearing broker must re-trigger queues stuck in finalize
		// backoff, or they delay namespace termination. Generation-gated:
		// status-only broker updates must not fan out SEMP syncs.
		Watches(&eventbrokerv1beta1.PubSubPlusEventBroker{},
			handler.EnqueueRequestsFromMapFunc(r.allQueues),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(r)
}

// allQueues re-resolves every Queue; selector and broker changes are rare and
// cheap to fan out.
func (r *QueueReconciler) allQueues(ctx context.Context, _ client.Object) []ctrl.Request {
	queueList := &eventbrokerv1beta1.QueueList{}
	if err := r.List(ctx, queueList); err != nil {
		log.FromContext(ctx).Error(err, "Failed to list Queues for QueueSelector change")
		return nil
	}
	requests := make([]ctrl.Request, 0, len(queueList.Items))
	for _, queue := range queueList.Items {
		requests = append(requests, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: queue.Namespace, Name: queue.Name}})
	}
	return requests
}
