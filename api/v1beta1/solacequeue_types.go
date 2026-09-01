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

package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// QueueSpec defines the desired state of Queue: exactly one queue on the
// broker per resource. The target broker is never chosen by the Queue author:
// a QueueSelector in the broker's namespace claims the queue, else the
// operator default applies.
type QueueSpec struct {
	//+kubebuilder:validation:Required
	// VpnName is the Message VPN containing the queue.
	VpnName string `json:"vpn_name"`

	//+optional
	// QueueName is the name of the queue on the broker. Defaults to
	// metadata.name; set it when the queue name contains characters not
	// allowed in Kubernetes object names (e.g. '/' or uppercase).
	QueueName string `json:"queue_name,omitempty"`

	//+kubebuilder:validation:Required
	// User is the queue owner; all other clients get no-access permission.
	User string `json:"user"`

	//+optional
	//+kubebuilder:default:=true
	IngressEnabled *bool `json:"ingress_enabled,omitempty"`

	//+optional
	//+kubebuilder:default:=true
	EgressEnabled *bool `json:"egress_enabled,omitempty"`

	//+optional
	//+kubebuilder:default:=non-exclusive
	//+kubebuilder:validation:Enum=exclusive;non-exclusive
	AccessType string `json:"access_type,omitempty"`

	//+optional
	//+kubebuilder:default:=#nodmq
	DeadMessageQueue string `json:"dead_message_queue,omitempty"`

	//+optional
	//+kubebuilder:default:=1000
	MaxQueueSizeMegabytes *int64 `json:"max_queue_size_megabytes,omitempty"`

	//+optional
	//+kubebuilder:default:=10
	MaxMessageSizeMegabytes *int64 `json:"max_message_size_megabytes,omitempty"`

	//+optional
	//+kubebuilder:default:=0
	MaxTtlSeconds *int64 `json:"max_ttl_seconds,omitempty"`

	//+optional
	//+kubebuilder:default:=0
	MaxRedeliveryCount *int64 `json:"max_redelivery_count,omitempty"`

	//+optional
	//+kubebuilder:default:=false
	// RedeliveryDelayEnabled requires local transactions on the client.
	RedeliveryDelayEnabled *bool `json:"redelivery_delay_enabled,omitempty"`

	//+optional
	//+kubebuilder:default:=5000
	RedeliveryDelayInitialIntervalMilliseconds *int64 `json:"redelivery_delay_initial_interval_milliseconds,omitempty"`

	//+optional
	//+kubebuilder:default:=5000
	RedeliveryDelayMaxIntervalMilliseconds *int64 `json:"redelivery_delay_max_interval_milliseconds,omitempty"`

	//+optional
	//+kubebuilder:default:=100
	RedeliveryDelayMultiplier *int64 `json:"redelivery_delay_multiplier,omitempty"`

	//+optional
	//+kubebuilder:default:=0
	PartitionCount *int64 `json:"partition_count,omitempty"`

	//+optional
	//+kubebuilder:default:=5
	PartitionRebalanceDelaySeconds *int64 `json:"partition_rebalance_delay_seconds,omitempty"`

	//+optional
	//+kubebuilder:default:=3
	PartitionRebalanceMaxHandoffTimeSeconds *int64 `json:"partition_rebalance_max_handoff_time_seconds,omitempty"`

	//+optional
	//+kubebuilder:default:=1000
	// MaxBindCount is the maximum number of consumer flows that can bind.
	MaxBindCount *int64 `json:"max_bind_count,omitempty"`

	//+optional
	//+kubebuilder:default:=10000
	//+kubebuilder:validation:Minimum=1
	//+kubebuilder:validation:Maximum=1000000
	// MaxDeliveredUnackedMsgsPerFlow set to 1 gives strict in-order
	// redelivery of nacked messages.
	MaxDeliveredUnackedMsgsPerFlow *int64 `json:"max_delivered_unacked_msgs_per_flow,omitempty"`

	//+optional
	//+kubebuilder:default:=never
	//+kubebuilder:validation:Enum=always;when-queue-enabled;never
	// RejectMsgToSenderOnDiscardBehavior defaults to never per Solace
	// recommendation to avoid head-of-line blocking.
	RejectMsgToSenderOnDiscardBehavior string `json:"reject_msg_to_sender_on_discard_behavior,omitempty"`

	//+optional
	// Subscriptions lists topic subscriptions for the queue.
	Subscriptions []string `json:"subscriptions,omitempty"`

	//+optional
	//+kubebuilder:default:=delete
	//+kubebuilder:validation:Enum=delete;retain
	// ReclaimPolicy: delete (default) removes the broker queue with this resource; retain orphans it instead.
	ReclaimPolicy QueueReclaimPolicy `json:"reclaim_policy,omitempty"`
}

// QueueReclaimPolicy controls whether deleting a Queue resource also deletes the queue it manages on the broker.
type QueueReclaimPolicy string

const (
	QueueReclaimDelete QueueReclaimPolicy = "delete"
	QueueReclaimRetain QueueReclaimPolicy = "retain"
)

// QueueStatus defines the observed state of Queue
type QueueStatus struct {
	//+optional
	// QueueName is the queue this resource currently manages on the broker;
	// on a queue_name change the previous queue is deleted (or retained per
	// reclaim_policy) based on it.
	QueueName string `json:"queueName,omitempty"`

	//+optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:printcolumn:name="VPN",type=string,JSONPath=`.spec.vpn_name`
//+kubebuilder:printcolumn:name="Queue",type=string,JSONPath=`.status.queueName`
//+kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=='Ready')].status`

// Queue declaratively manages one queue and its topic subscriptions on a
// PubSubPlusEventBroker via SEMP.
type Queue struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   QueueSpec   `json:"spec,omitempty"`
	Status QueueStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// QueueList contains a list of Queue
type QueueList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Queue `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Queue{}, &QueueList{})
}
