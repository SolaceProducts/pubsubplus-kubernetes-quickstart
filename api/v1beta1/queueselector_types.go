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

// QueueSelectorSpec declares which Queue resources the broker in this
// selector's namespace serves. Routing is owned by the broker operator, not
// by the Queue authors: a Queue never references a broker itself.
type QueueSelectorSpec struct {
	//+optional
	// EventBrokerRef names the PubSubPlusEventBroker in this resource's
	// namespace that serves the selected queues. Defaults to the single
	// broker deployed in the namespace.
	EventBrokerRef string `json:"eventBrokerRef,omitempty"`

	//+optional
	// NamespaceSelector matches the namespaces whose Queue resources are
	// served. Unset, it matches only this resource's own namespace (an
	// ephemeral environment where broker and queues share the namespace).
	NamespaceSelector *metav1.LabelSelector `json:"namespaceSelector,omitempty"`
}

//+kubebuilder:object:root=true
//+kubebuilder:printcolumn:name="Broker",type=string,JSONPath=`.spec.eventBrokerRef`

// QueueSelector assigns Queue resources to the broker in its namespace.
type QueueSelector struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec QueueSelectorSpec `json:"spec,omitempty"`
}

//+kubebuilder:object:root=true

// QueueSelectorList contains a list of QueueSelector
type QueueSelectorList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []QueueSelector `json:"items"`
}

func init() {
	SchemeBuilder.Register(&QueueSelector{}, &QueueSelectorList{})
}
