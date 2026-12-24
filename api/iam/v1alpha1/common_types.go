package v1alpha1

const (
	SubjectKindUser  = "User"
	SubjectKindGroup = "Group"
)

// A user or a group.
// +kubebuilder:validation:XValidation:rule="self.kind != 'User' || !self.name.startsWith('token:')",message="a user name does not start with token:"
// +kubebuilder:validation:XValidation:rule="self.kind != 'Group' || !self.name.startsWith('scope:')",message="a group does not start with scope:"
type SubjectRef struct {
	// User or Group.
	// +kubebuilder:validation:Enum=User;Group
	Kind string `json:"kind"`
	// The name of the user or group.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}
