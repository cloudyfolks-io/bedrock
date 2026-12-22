package v1alpha1

const (
	ImageScopeCluster = "cluster"
	ImageScopeProject = "project"
)

// A reference to an image.
type ImageRef struct {
	// The name of the image.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// cluster for a ClusterImage, project for an Image of the project.
	// +kubebuilder:validation:Enum=cluster;project
	// +kubebuilder:default=cluster
	// +optional
	Scope string `json:"scope,omitempty"`
}
