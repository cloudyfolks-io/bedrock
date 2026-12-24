package v1alpha1

import (
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The wanted state of an addon.
type AddonSpec struct {
	// Whether the addon is installed.
	Enabled bool `json:"enabled"`
	// The version of the addon, the minor line of its upstream release such as
	// 1.21. Empty keeps the installed version, or installs the newest one.
	// +kubebuilder:validation:MaxLength=32
	// +optional
	Version string `json:"version,omitempty"`
	// Settings of the addon.
	// +kubebuilder:validation:Type=object
	// +kubebuilder:pruning:PreserveUnknownFields
	// +optional
	Values *apiextensionsv1.JSON `json:"values,omitempty"`
}

// The state of an addon.
type AddonStatus struct {
	commonv1.CommonStatus `json:",inline"`
	// The installed version.
	// +optional
	Version string `json:"version,omitempty"`
	// The version that is being rolled out. Empty when no roll runs, and for an
	// addon without versions.
	// +optional
	TargetVersion string `json:"targetVersion,omitempty"`
	// The Bedrock release of the last roll that started.
	// +optional
	ReleaseVersion string `json:"releaseVersion,omitempty"`
	// When the running roll started. Empty when no roll runs.
	// +optional
	RollStartedAt *metav1.Time `json:"rollStartedAt,omitempty"`
	// The version whose operator and drivers are rolled out, of the last roll
	// that started. Ceph moves to the image of this version. Only rook-ceph has it.
	// +optional
	AppliedVersion string `json:"appliedVersion,omitempty"`
	// What spec.version may be set to now.
	// +optional
	AvailableVersions []string `json:"availableVersions,omitempty"`
}

// An optional component of the platform.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Enabled",type=boolean,JSONPath=`.spec.enabled`
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.status.version`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="!(self.metadata.name in ['rook-ceph', 'kubevirt', 'monitoring']) || self.spec.enabled",message="the addon is part of the platform and cannot be disabled",messageExpression="self.metadata.name + ' is part of the platform and cannot be disabled'"
type Addon struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              AddonSpec   `json:"spec"`
	Status            AddonStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type AddonList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Addon `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Addon{}, &AddonList{})
}
