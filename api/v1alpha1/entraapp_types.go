package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// EntraAppStatus defines the observed state of EntraApp.
type EntraAppStatus struct {
	// observedGeneration is the generation the conditions describe.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// objectID is the app registration's ID in Entra. The controller treats it as a hint
	// and checks the app's owner tag before it changes anything.
	// +optional
	ObjectID string `json:"objectID,omitempty"`

	// clientID is the ID the app signs in with.
	// +optional
	ClientID string `json:"clientID,omitempty"`

	// principalID is the object ID of the app's service principal, which role grants name.
	// +optional
	PrincipalID string `json:"principalID,omitempty"`

	// createStartedAt is when the controller last asked Entra to create the app.
	// Entra can take minutes to show a new app, so a "not found" soon after this is not trusted.
	// +optional
	CreateStartedAt *metav1.Time `json:"createStartedAt,omitempty"`

	// conditions holds Ready, which a Crossplane composition waits on.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// EntraApp is one Entra app registration that one pod identity can sign in as.
// It has no spec, because the controller derives the Entra name, the URI and the trusted
// service account from this object's namespace and name.
// A team can then never ask for another team's app, or let another team's pod sign in.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63",message="name can be at most 63 characters"
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
// +kubebuilder:printcolumn:name="Client ID",type=string,JSONPath=`.status.clientID`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type EntraApp struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// status defines the observed state of EntraApp
	// +optional
	Status EntraAppStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// EntraAppList contains a list of EntraApp
type EntraAppList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []EntraApp `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &EntraApp{}, &EntraAppList{})
		return nil
	})
}
