package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// EntraAppRoleSpec names one role and the app that offers it. Nothing here is an Entra ID.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="a role can't be changed, only deleted and made again"
// +kubebuilder:validation:XValidation:rule="has(self.appName) != has(self.sharedRole)",message="set exactly one of appName and sharedRole"
// +kubebuilder:validation:XValidation:rule="!has(self.sharedRole) || self.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="a shared role's name can only hold lowercase letters, numbers and dashes"
type EntraAppRoleSpec struct {
	// name is the role's name, such as Data.Read.
	// For a shared role, it must be this namespace's name. The controller puts it into the pattern that its operator set.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9._-]*$`
	// +kubebuilder:validation:MaxLength=63
	// +required
	Name string `json:"name"`

	// appName is the EntraApp in this namespace that offers the role.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +optional
	AppName string `json:"appName,omitempty"`

	// sharedRole is a kind of role that the controller's operator lets every team add to one shared app.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +optional
	SharedRole string `json:"sharedRole,omitempty"`
}

// EntraAppRoleStatus defines the observed state of EntraAppRole.
type EntraAppRoleStatus struct {
	// observedGeneration is the generation the conditions describe.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// addStartedAt is when the controller last asked Entra to add the role.
	// Entra can hide a new role for a while, so a delete soon after this looks again.
	// +optional
	AddStartedAt *metav1.Time `json:"addStartedAt,omitempty"`

	// removedAt is when the controller last asked Entra to remove the role.
	// Another write can bring the role back from an old list, so the controller looks again after this.
	// +optional
	RemovedAt *metav1.Time `json:"removedAt,omitempty"`

	// conditions holds Ready, which a Crossplane composition waits on.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// EntraAppRole is one role that an app offers. An EntraGrant in the same namespace gives it to a caller.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
// +kubebuilder:printcolumn:name="Role",type=string,JSONPath=`.spec.name`
// +kubebuilder:printcolumn:name="App",type=string,JSONPath=`.spec.appName`
// +kubebuilder:printcolumn:name="Shared Role",type=string,JSONPath=`.spec.sharedRole`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type EntraAppRole struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of EntraAppRole
	// +required
	Spec EntraAppRoleSpec `json:"spec"`

	// status defines the observed state of EntraAppRole
	// +optional
	Status EntraAppRoleStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// EntraAppRoleList contains a list of EntraAppRole
type EntraAppRoleList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []EntraAppRole `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &EntraAppRole{}, &EntraAppRoleList{})
		return nil
	})
}
