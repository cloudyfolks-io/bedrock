package v1alpha1

import (
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The Secret with the login of an upstream registry.
type RegistryMirrorSecretRef struct {
	// The name of the Secret in the namespace bedrock-registry.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// The wanted state of a pull-through cache of one upstream registry.
// +kubebuilder:validation:XValidation:rule="has(self.credentialsSecretRef) == has(oldSelf.credentialsSecretRef)",message="a mirror keeps its login or its lack of one: the cache holds what the login can read"
type RegistryMirrorSpec struct {
	// The registry as image references name it, such as docker.io or
	// ghcr.io. The hosts pull the images of this name through the mirror.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+(:[0-9]{1,5})?|[a-z0-9]([a-z0-9-]*[a-z0-9])?:[0-9]{1,5})$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="upstream is immutable"
	// +kubebuilder:validation:XValidation:rule="self != 'index.docker.io' && self != 'registry-1.docker.io'",message="name Docker Hub docker.io"
	Upstream string `json:"upstream"`
	// The address that the mirror fetches from. Empty means https at the
	// name of upstream, and https://registry-1.docker.io for docker.io.
	// +kubebuilder:validation:Pattern=`^https://[^/?#@\s$]+/?$`
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	URL string `json:"url,omitempty"`
	// Other https origins that may issue the tokens of the upstream. They
	// get the login.
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:Pattern=`^https://[^/?#@\s$]+/?$`
	// +kubebuilder:validation:items:MaxLength=2048
	// +optional
	TrustedRealms []string `json:"trustedRealms,omitempty"`
	// CA certificates in PEM that sign the certificate of the upstream,
	// besides the public ones.
	// +kubebuilder:validation:MaxLength=65536
	// +optional
	CABundle string `json:"caBundle,omitempty"`
	// The login of the upstream. The Secret has the type
	// registry.cloudyfolks.io/upstream and the keys url, username and
	// password. url is the address that the login is for.
	// +optional
	CredentialsSecretRef *RegistryMirrorSecretRef `json:"credentialsSecretRef,omitempty"`
	// Every login and every host may pull what the login of the upstream can
	// read, also private images. Without it, only who may update the mirror
	// pulls through a mirror with a login, and the hosts do not use it. A
	// mirror without a login is open to every login and host.
	// +optional
	Shared bool `json:"shared,omitempty"`
	// The mirror drops a cached image after this time, at least 1h.
	// +kubebuilder:default="168h"
	// +kubebuilder:validation:XValidation:rule="self >= duration('1h')",message="ttl is at least 1h"
	// +kubebuilder:validation:Format=duration
	// +optional
	TTL *metav1.Duration `json:"ttl,omitempty"`
}

// The observed state of the mirror.
type RegistryMirrorStatus struct {
	commonv1.CommonStatus `json:",inline"`
	// The path of the images of the upstream on the registry host.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`
}

// A pull-through cache of one upstream registry.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=regmirror
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 40 && self.metadata.name.matches('^[a-z0-9]+(-+[a-z0-9]+)*$')",message="the name is a path segment of at most 40 characters: letters, digits and dashes"
// +kubebuilder:printcolumn:name="Upstream",type=string,JSONPath=`.spec.upstream`
// +kubebuilder:printcolumn:name="Endpoint",type=string,JSONPath=`.status.endpoint`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type RegistryMirror struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              RegistryMirrorSpec   `json:"spec"`
	Status            RegistryMirrorStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type RegistryMirrorList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RegistryMirror `json:"items"`
}

func init() {
	SchemeBuilder.Register(&RegistryMirror{}, &RegistryMirrorList{})
}
