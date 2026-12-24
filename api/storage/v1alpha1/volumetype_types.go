package v1alpha1

import (
	"strings"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// DefaultVolumeType is the type whose class the storage add-on creates.
const DefaultVolumeType = "block"

const volumeTypeClassPrefix = "vt-"

// ClassOfType is the name of the StorageClass of a volume type.
func ClassOfType(name string) string {
	if name == DefaultVolumeType {
		return name
	}
	return volumeTypeClassPrefix + name
}

// TypeOfClass is the volume type of a StorageClass, or empty when the class
// belongs to no type.
func TypeOfClass(class string) string {
	if class == DefaultVolumeType {
		return class
	}
	name, found := strings.CutPrefix(class, volumeTypeClassPrefix)
	if !found || name == DefaultVolumeType {
		return ""
	}
	return name
}

// The wanted state of the volume type.
type VolumeTypeSpec struct {
	// What the type offers, for the users who choose it.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	Description string `json:"description,omitempty"`
	// The device class of the OSDs that hold the data. Empty means the
	// Setting storage.device-class. It cannot be changed.
	// +kubebuilder:validation:Pattern=`^[a-z]([a-z0-9-]{0,14}[a-z0-9])?$`
	// +optional
	DeviceClass string `json:"deviceClass,omitempty"`
	// Keeps the data erasure coded instead of replicated. It cannot be changed.
	// +optional
	ErasureCoded *ErasureCoding `json:"erasureCoded,omitempty"`
	// Encrypts the data of every volume of the type. It cannot be changed.
	// +optional
	Encryption *VolumeEncryption `json:"encryption,omitempty"`
	// The most that one VirtualMachine or pod of a project reads from and
	// writes to one disk of the type. A change reaches running workloads.
	// +optional
	Limits *VolumeLimits `json:"limits,omitempty"`
}

// The most that a workload gets of one disk. A value that is not set is not
// limited.
// +kubebuilder:validation:XValidation:rule="!has(self.readBytesPerSecond) || quantity(string(self.readBytesPerSecond)).compareTo(quantity('1Mi')) >= 0",message="readBytesPerSecond must be at least 1Mi"
// +kubebuilder:validation:XValidation:rule="!has(self.writeBytesPerSecond) || quantity(string(self.writeBytesPerSecond)).compareTo(quantity('1Mi')) >= 0",message="writeBytesPerSecond must be at least 1Mi"
type VolumeLimits struct {
	// Read operations per second.
	// +kubebuilder:validation:Minimum=100
	// +optional
	ReadIOPS *int64 `json:"readIOPS,omitempty"`
	// Write operations per second.
	// +kubebuilder:validation:Minimum=100
	// +optional
	WriteIOPS *int64 `json:"writeIOPS,omitempty"`
	// Bytes read per second.
	// +optional
	ReadBytesPerSecond *resource.Quantity `json:"readBytesPerSecond,omitempty"`
	// Bytes written per second.
	// +optional
	WriteBytesPerSecond *resource.Quantity `json:"writeBytesPerSecond,omitempty"`
}

// How the volumes of a type are encrypted.
type VolumeEncryption struct {
	// The key that protects the data. Platform is the one key of the cluster.
	// +kubebuilder:validation:Enum=Platform
	Key string `json:"key"`
}

// EncryptionKeyPlatform is the key of the cluster.
const EncryptionKeyPlatform = "Platform"

// How erasure coding splits each object. Every chunk is on another host.
type ErasureCoding struct {
	// The chunks that hold the data.
	// +kubebuilder:validation:Minimum=2
	// +kubebuilder:validation:Maximum=8
	DataChunks int32 `json:"dataChunks"`
	// The chunks that can be lost.
	// +kubebuilder:validation:Minimum=2
	// +kubebuilder:validation:Maximum=4
	CodingChunks int32 `json:"codingChunks"`
}

// The observed state of the volume type.
type VolumeTypeStatus struct {
	commonv1.CommonStatus `json:",inline"`
}

// A kind of block storage that a Volume or a root disk can name.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=vtype
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 40",message="the name must have at most 40 characters"
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label"
// +kubebuilder:validation:XValidation:rule="has(self.spec) && has(self.spec.deviceClass) ? has(oldSelf.spec) && has(oldSelf.spec.deviceClass) && self.spec.deviceClass == oldSelf.spec.deviceClass : !(has(oldSelf.spec) && has(oldSelf.spec.deviceClass))",message="the device class cannot be changed"
// +kubebuilder:validation:XValidation:rule="(has(self.spec) && has(self.spec.erasureCoded)) == (has(oldSelf.spec) && has(oldSelf.spec.erasureCoded)) && (!(has(self.spec) && has(self.spec.erasureCoded)) || self.spec.erasureCoded == oldSelf.spec.erasureCoded)",message="the erasure coding cannot be changed"
// +kubebuilder:validation:XValidation:rule="(has(self.spec) && has(self.spec.encryption)) == (has(oldSelf.spec) && has(oldSelf.spec.encryption)) && (!(has(self.spec) && has(self.spec.encryption)) || self.spec.encryption == oldSelf.spec.encryption)",message="the encryption cannot be changed"
// +kubebuilder:validation:XValidation:rule="self.metadata.name != 'block' || !has(self.spec) || (!has(self.spec.deviceClass) && !has(self.spec.erasureCoded) && !has(self.spec.encryption))",message="the type block takes no device class, erasure coding or encryption; set storage.device-class"
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Description",type=string,JSONPath=`.spec.description`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type VolumeType struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +optional
	Spec   VolumeTypeSpec   `json:"spec,omitempty"`
	Status VolumeTypeStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type VolumeTypeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VolumeType `json:"items"`
}

func init() {
	SchemeBuilder.Register(&VolumeType{}, &VolumeTypeList{})
}
