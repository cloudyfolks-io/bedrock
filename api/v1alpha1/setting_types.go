package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The value of a setting.
type SettingSpec struct {
	// The value. Empty means the default.
	// +optional
	Value string `json:"value,omitempty"`
}

// The state of a setting.
type SettingStatus struct {
	// The generation of the object that this status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// The default value.
	// +optional
	Default string `json:"default,omitempty"`
	// The value in force.
	// +optional
	Applied string `json:"applied,omitempty"`
	// The conditions of the setting.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// A platform setting. The object name is the setting name.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Value",type=string,JSONPath=`.spec.value`
// +kubebuilder:printcolumn:name="Default",type=string,JSONPath=`.status.default`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Setting struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              SettingSpec   `json:"spec,omitempty"`
	Status            SettingStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type SettingList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Setting `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Setting{}, &SettingList{})
}
