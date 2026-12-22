package v1alpha1

import (
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	BuildTypeDockerfile = "dockerfile"
	BuildTypeBuildpacks = "buildpacks"

	BuildSizeSmall  = "s"
	BuildSizeMedium = "m"
	BuildSizeLarge  = "l"

	BuildPhasePending   = "Pending"
	BuildPhaseRunning   = "Running"
	BuildPhaseSucceeded = "Succeeded"
	BuildPhaseFailed    = "Failed"

	// LabelBuildConfig names the BuildConfig that a Build was instantiated from.
	LabelBuildConfig = "bedrock.cloudyfolks.io/build-config"
	// AnnotationBuildConfigUID holds the UID of that BuildConfig.
	AnnotationBuildConfigUID = "bedrock.cloudyfolks.io/build-config-uid"
	// AnnotationBuildConfigGeneration holds the generation of the BuildConfig at the instantiate.
	AnnotationBuildConfigGeneration = "bedrock.cloudyfolks.io/build-config-generation"

	// BuildGitSecretCAKey is the optional key of the git Secret with the PEM CA bundle of the git server.
	BuildGitSecretCAKey = "ca.crt"
)

// A git repository to build.
type BuildGitSource struct {
	// The HTTPS URL of the repository.
	// +kubebuilder:validation:MinLength=9
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^https://[^\s/@]+(/[^\s]*)?$`
	URL string `json:"url"`
	// The branch, tag or commit.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^[^\s-][^\s]*$`
	Revision string `json:"revision"`
	// The Secret with the git credentials.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +optional
	SecretRef string `json:"secretRef,omitempty"`
}

// The source of a build.
type BuildSource struct {
	// A git repository.
	Git BuildGitSource `json:"git"`
}

// Where the image goes.
type BuildOutput struct {
	// The image reference to push.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^[a-z0-9][a-z0-9.-]*(:[0-9]+)?(/[a-z0-9._-]+)+(:[A-Za-z0-9._-]+)?$`
	Image string `json:"image"`
	// The Secret with the registry credentials.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	PushSecretRef string `json:"pushSecretRef"`
}

// The build cache.
type BuildCache struct {
	// Reuse layers from earlier builds.
	// +optional
	Enabled bool `json:"enabled,omitempty"`
}

// The network of the build.
type BuildNetwork struct {
	// The Subnet that the build runs in.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +optional
	SubnetRef string `json:"subnetRef,omitempty"`
}

// What to build.
type BuildSpec struct {
	// dockerfile or buildpacks.
	// +kubebuilder:validation:Enum=dockerfile;buildpacks
	// +kubebuilder:default=dockerfile
	// +optional
	Type string `json:"type,omitempty"`
	// The source code.
	Source BuildSource `json:"source"`
	// The directory in the repository that is built.
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('/') && !self.split('/').exists(part, part == '..')",message="the path must be relative and without .."
	// +kubebuilder:default="."
	// +optional
	ContextPath string `json:"contextPath,omitempty"`
	// The path of the Dockerfile.
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('/') && !self.split('/').exists(part, part == '..')",message="the path must be relative and without .."
	// +kubebuilder:default=Dockerfile
	// +optional
	DockerfilePath string `json:"dockerfilePath,omitempty"`
	// Where the image goes.
	Output BuildOutput `json:"output"`
	// The build cache.
	// +kubebuilder:default={}
	// +optional
	Cache BuildCache `json:"cache"`
	// The size of the build machine: s, m or l.
	// +kubebuilder:validation:Enum=s;m;l
	// +kubebuilder:default=m
	// +optional
	Size string `json:"size,omitempty"`
	// The time limit of the build.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`
	// The network of the build.
	// +optional
	Network BuildNetwork `json:"network,omitempty"`
}

// The observed state of the build.
type BuildStatus struct {
	commonv1.CommonStatus `json:",inline"`
	// Pending, Running, Succeeded or Failed.
	// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Failed
	// +optional
	Phase string `json:"phase,omitempty"`
	// Why the build failed.
	// +optional
	Reason string `json:"reason,omitempty"`
	// The Job that runs the build.
	// +optional
	JobName string `json:"jobName,omitempty"`
	// When the build began.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	// When the build ended.
	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
	// The image that was pushed.
	// +optional
	Image string `json:"image,omitempty"`
	// Digest is the digest of the pushed image, as the build tool reported it.
	// +kubebuilder:validation:Pattern=`^sha256:[a-f0-9]{64}$`
	// +optional
	Digest string `json:"digest,omitempty"`
	// Commit is the git commit that the clone resolved the revision to.
	// +kubebuilder:validation:Pattern=`^[a-f0-9]{40,64}$`
	// +optional
	Commit string `json:"commit,omitempty"`
}

// One build of a container image.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 52",message="the name must have at most 52 characters"
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label"
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.type`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Image",type=string,JSONPath=`.spec.output.image`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Build struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="a build is immutable"
	Spec   BuildSpec   `json:"spec"`
	Status BuildStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type BuildList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Build `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Build{}, &BuildList{})
}
