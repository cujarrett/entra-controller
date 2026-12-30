package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// EntraGrantSpec gives one caller one role. It holds no Entra IDs. The role is always one in the
// grant's own namespace, so a grant can never name another team's role.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="a grant can't be changed, only deleted and made again"
type EntraGrantSpec struct {
	// caller is the EntraApp that gets the role.
	// +required
	Caller GrantCaller `json:"caller"`

	// role is what the caller gets.
	// +required
	Role GrantRole `json:"role"`
}

// GrantCaller names an EntraApp.
type GrantCaller struct {
	// namespace defaults to the grant's own.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// name is the EntraApp's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +required
	Name string `json:"name"`
}

// GrantRole names an EntraAppRole in the grant's own namespace.
// The grant sits with the team that owns the role, so that team decides who gets in.
type GrantRole struct {
	// name is the EntraAppRole's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name"`
}

// EntraGrantStatus defines the observed state of EntraGrant.
type EntraGrantStatus struct {
	// observedGeneration is the generation the conditions describe.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// principalID is the caller's service principal. The controller checks
	// that it belongs to the caller before it changes anything.
	// +optional
	PrincipalID string `json:"principalID,omitempty"`

	// resourceID is the service principal that offers the role. The controller checks it the same way.
	// +optional
	ResourceID string `json:"resourceID,omitempty"`

	// grantStartedAt is when the controller last asked Entra for the grant.
	// Entra can hide a new grant for a while, so a delete soon after this looks again.
	// +optional
	GrantStartedAt *metav1.Time `json:"grantStartedAt,omitempty"`

	// conditions holds Ready, which a Crossplane composition waits on.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// EntraGrant gives one app one role that another app offers.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
// +kubebuilder:printcolumn:name="Caller",type=string,JSONPath=`.spec.caller.name`
// +kubebuilder:printcolumn:name="Role",type=string,JSONPath=`.spec.role.name`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type EntraGrant struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of EntraGrant
	// +required
	Spec EntraGrantSpec `json:"spec"`

	// status defines the observed state of EntraGrant
	// +optional
	Status EntraGrantStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// EntraGrantList contains a list of EntraGrant
type EntraGrantList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []EntraGrant `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &EntraGrant{}, &EntraGrantList{})
		return nil
	})
}
