package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	ImageTypeDisk = "disk"
	ImageTypeISO  = "iso"

	ImageScopeCluster = "cluster"
	ImageScopeProject = "project"

	ImagePhasePending          = "Pending"
	ImagePhaseWaitingForUpload = "WaitingForUpload"
	ImagePhaseImporting        = "Importing"
	ImagePhaseReady            = "Ready"
	ImagePhaseFailed           = "Failed"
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

// The operating system of an image.
type ImageOS struct {
	// The family, such as linux or windows.
	// +optional
	Family string `json:"family,omitempty"`
	// The version of the operating system.
	// +optional
	Version string `json:"version,omitempty"`
	// The preference that VMs from the image get.
	// +optional
	Preference string `json:"preference,omitempty"`
	// The name that people see.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	DisplayName string `json:"displayName,omitempty"`
	// The CPU architecture.
	// +kubebuilder:validation:Enum=amd64;arm64
	// +optional
	Architecture string `json:"architecture,omitempty"`
}

// A container image that holds a disk.
type ImageRegistrySource struct {
	// The image reference.
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`
	// The Secret with the registry credentials.
	// +optional
	PullSecretRef string `json:"pullSecretRef,omitempty"`
}

// A file on a web server.
type ImageHTTPSource struct {
	// The URL of the file.
	// +kubebuilder:validation:MinLength=1
	URL string `json:"url"`
	// The checksum that the file must have.
	// +optional
	Checksum string `json:"checksum,omitempty"`
	// The Secret with the credentials of the server.
	// +optional
	SecretRef string `json:"secretRef,omitempty"`
	// The ConfigMap with the CA certificate of the server.
	// +optional
	CAConfigMap string `json:"caConfigMap,omitempty"`
}

// A file that the user uploads.
type ImageUploadSource struct{}

// A Volume to make the image from.
type ImageVolumeSource struct {
	// The name of the Volume.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// Where the image comes from. Set one field.
// +kubebuilder:validation:XValidation:rule="[has(self.registry), has(self.http), has(self.upload), has(self.volumeRef)].filter(set, set).size() == 1",message="exactly one source must be set"
type ImageSource struct {
	// A container registry.
	// +optional
	Registry *ImageRegistrySource `json:"registry,omitempty"`
	// A web server.
	// +optional
	HTTP *ImageHTTPSource `json:"http,omitempty"`
	// An upload by the user.
	// +optional
	Upload *ImageUploadSource `json:"upload,omitempty"`
	// An existing Volume.
	// +optional
	VolumeRef *ImageVolumeSource `json:"volumeRef,omitempty"`
}

// When to import the source again.
type ImageRefresh struct {
	// The schedule in cron format.
	// +kubebuilder:validation:MinLength=1
	Schedule string `json:"schedule"`
	// How many old versions to keep.
	// +kubebuilder:validation:Minimum=1
	// +optional
	Keep int32 `json:"keep,omitempty"`
}

// The wanted state of the image.
// +kubebuilder:validation:XValidation:rule="!has(self.refresh) || has(self.source.registry)",message="refresh needs a registry source"
// +kubebuilder:validation:XValidation:rule="!has(self.refresh) || !has(self.type) || self.type != \"iso\"",message="refresh is not allowed for an iso image"
type ImageSpec struct {
	// disk or iso.
	// +kubebuilder:validation:Enum=disk;iso
	// +kubebuilder:default=disk
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="type is immutable"
	// +optional
	Type string `json:"type,omitempty"`
	// The operating system in the image.
	// +optional
	OS *ImageOS `json:"os,omitempty"`
	// Where the image comes from.
	Source ImageSource `json:"source"`
	// When to import the source again.
	// +optional
	Refresh *ImageRefresh `json:"refresh,omitempty"`
	// The size of the image disk in GiB.
	// +kubebuilder:validation:Minimum=1
	// +optional
	SizeGi int32 `json:"sizeGi,omitempty"`
}

// An imported version of an image.
type ImageVersion struct {
	// The digest of the content.
	Digest string `json:"digest"`
	// When the version was imported.
	// +optional
	Time *metav1.Time `json:"time,omitempty"`
	// The object that holds the data of the version.
	// +optional
	DataSource string `json:"dataSource,omitempty"`
}

// The observed state of the image.
type ImageStatus struct {
	CommonStatus `json:",inline"`
	// Pending, WaitingForUpload, Importing, Ready or Failed.
	// +kubebuilder:validation:Enum=Pending;WaitingForUpload;Importing;Ready;Failed
	// +optional
	Phase string `json:"phase,omitempty"`
	// The digest of the current version.
	// +optional
	Digest string `json:"digest,omitempty"`
	// The size of the image in bytes.
	// +optional
	SizeBytes int64 `json:"sizeBytes,omitempty"`
	// The object that holds the data of the current version.
	// +optional
	DataSource string `json:"dataSource,omitempty"`
	// The progress of the import.
	// +optional
	Progress string `json:"progress,omitempty"`
	// Where to upload the file.
	// +optional
	UploadURL string `json:"uploadURL,omitempty"`
	// The imported versions.
	// +optional
	// +listType=atomic
	Versions []ImageVersion `json:"versions,omitempty"`
}

// An image that every project can use.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=cimg
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.type`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Bytes",type=integer,JSONPath=`.status.sizeBytes`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type ClusterImage struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ImageSpec   `json:"spec"`
	Status            ImageStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ClusterImageList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ClusterImage `json:"items"`
}

// An image of one project.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=img
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.type`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Bytes",type=integer,JSONPath=`.status.sizeBytes`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Image struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ImageSpec   `json:"spec"`
	Status            ImageStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ImageList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Image `json:"items"`
}

func init() {
	SchemeBuilder.Register(&ClusterImage{}, &ClusterImageList{}, &Image{}, &ImageList{})
}
