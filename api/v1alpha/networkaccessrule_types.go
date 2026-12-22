// SPDX-License-Identifier: AGPL-3.0-only

package v1alpha

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// NetworkAccessRule lets workloads whose tokens come from one of the project's
// registered identity issuers, and match every claim, join one network in the
// rule's namespace. A network with no accepted rule admits no workload by token.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Network",type="string",JSONPath=".spec.networkRef.name"
// +kubebuilder:printcolumn:name="Issuer",type="string",JSONPath=".spec.issuerRef.name"
// +kubebuilder:printcolumn:name="Accepted",type="string",JSONPath=".status.conditions[?(@.type=='Accepted')].status"
// +kubebuilder:printcolumn:name="Reason",type="string",JSONPath=".status.conditions[?(@.type=='Accepted')].reason"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
type NetworkAccessRule struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   NetworkAccessRuleSpec   `json:"spec"`
	Status NetworkAccessRuleStatus `json:"status,omitempty"`
}

// NetworkAccessRuleSpec says which tokens may join which network.
type NetworkAccessRuleSpec struct {
	// NetworkRef names a Network in the rule's namespace. It can't change.
	// Creating the rule, changing its claims or enabling it needs networks.use
	// on this network, which roles grant for every network in a project.
	//
	// +required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="networkRef cannot be changed"
	NetworkRef PinnedReference `json:"networkRef"`

	// IssuerRef names a WorkloadIdentityIssuer in the project. It can't change.
	//
	// +required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="issuerRef cannot be changed"
	IssuerRef PinnedReference `json:"issuerRef"`

	// Claims are the conditions a token must meet, all of them.
	//
	// +required
	// +listType=map
	// +listMapKey=path
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	Claims []ClaimCondition `json:"claims"`

	// Disabled stops the rule from admitting anyone.
	//
	// +optional
	Disabled bool `json:"disabled,omitempty"`
}

// PinnedReference names one object, and no other created later under its name.
type PinnedReference struct {
	// Name is the object's name.
	//
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// UID is the object's metadata.uid. The rule admits no one while the
	// object of this name has another.
	//
	// +required
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=36
	UID types.UID `json:"uid"`
}

// ClaimCondition is one condition on a token's claim.
type ClaimCondition struct {
	// Path names one top-level claim, such as /sub. The claims iss, aud, exp,
	// nbf, iat and jti are checked separately and can't be named.
	//
	// +required
	// +kubebuilder:validation:MinLength=2
	// +kubebuilder:validation:MaxLength=129
	// +kubebuilder:validation:Pattern=`^/[^/~]{1,128}$`
	// +kubebuilder:validation:XValidation:rule="!(self in ['/iss','/aud','/exp','/nbf','/iat','/jti'])",message="iss, aud, exp, nbf, iat and jti are checked separately and cannot be named"
	Path string `json:"path"`

	// Operator is In: the claim is a string equal to the value.
	//
	// +required
	// +kubebuilder:validation:Enum=In
	Operator string `json:"operator"`

	// Values is the one value the claim must equal.
	//
	// +required
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=1
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	Values []string `json:"values"`
}

// NetworkAccessRuleStatus is what Connect reports. NSO never writes it.
type NetworkAccessRuleStatus struct {
	// Conditions: Accepted says whether the network's settings use the rule,
	// for the generation its observedGeneration names, and why not. Where the
	// settings have been applied is on Connect's gateway placements.
	//
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true

// NetworkAccessRuleList contains a list of NetworkAccessRule.
type NetworkAccessRuleList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NetworkAccessRule `json:"items"`
}
