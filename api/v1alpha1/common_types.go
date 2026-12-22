package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	SubjectKindUser  = "User"
	SubjectKindGroup = "Group"
)

// The state that every object reports.
type CommonStatus struct {
	// The generation of the object that this status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// The conditions of the object, such as Ready.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// A user or a group.
type SubjectRef struct {
	// User or Group.
	// +kubebuilder:validation:Enum=User;Group
	Kind string `json:"kind"`
	// The name of the user or group.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}
