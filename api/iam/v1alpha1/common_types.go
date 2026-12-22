package v1alpha1

const (
	SubjectKindUser  = "User"
	SubjectKindGroup = "Group"
)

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
