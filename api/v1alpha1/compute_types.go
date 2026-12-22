package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	DiskBusVirtio = "virtio"
	DiskBusSATA   = "sata"
	DiskBusSCSI   = "scsi"

	EvictionStrategyLiveMigrate           = "LiveMigrate"
	EvictionStrategyLiveMigrateIfPossible = "LiveMigrateIfPossible"
	EvictionStrategyNone                  = "None"

	VMPhaseStopped   = "Stopped"
	VMPhaseStarting  = "Starting"
	VMPhaseRunning   = "Running"
	VMPhaseMigrating = "Migrating"
	VMPhaseStopping  = "Stopping"
	VMPhaseFailed    = "Failed"

	VolumePhasePending   = "Pending"
	VolumePhaseAvailable = "Available"
	VolumePhaseInUse     = "InUse"
	VolumePhaseResizing  = "Resizing"
	VolumePhaseFailed    = "Failed"

	VolumeSnapshotPhasePending = "Pending"
	VolumeSnapshotPhaseReady   = "Ready"
	VolumeSnapshotPhaseFailed  = "Failed"
)

// The boot disk of a VM.
// +kubebuilder:validation:XValidation:rule="has(self.volumeRef) ? (!has(self.sizeGi) && !has(self.storageClass)) : has(self.sizeGi)",message="rootDisk.sizeGi is required without rootDisk.volumeRef, and rootDisk.volumeRef excludes sizeGi and storageClass"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.serial) || (has(self.serial) && self.serial == oldSelf.serial)",message="rootDisk.serial is immutable"
type VMRootDisk struct {
	// The size of the disk in GiB.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:XValidation:rule="self >= oldSelf",message="rootDisk.sizeGi can only grow"
	// +optional
	SizeGi int32 `json:"sizeGi,omitempty"`
	// The storage class of the disk.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="rootDisk.storageClass is immutable"
	// +optional
	StorageClass string `json:"storageClass,omitempty"`
	// The name of an existing Volume to boot from.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +optional
	VolumeRef string `json:"volumeRef,omitempty"`
	// The serial number that the guest sees for the disk.
	// +kubebuilder:validation:MaxLength=36
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]+$`
	// +optional
	Serial string `json:"serial,omitempty"`
	// Bus of the root disk. Without it, the bus of the root Volume, or else
	// the preferred bus of the preference, or else virtio.
	// +kubebuilder:validation:Enum=virtio;sata;scsi
	// +optional
	Bus string `json:"bus,omitempty"`
}

// A data disk of a VM.
type VMDisk struct {
	// The name of the Volume.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	VolumeRef string `json:"volumeRef"`
	// The disk bus: virtio, sata or scsi.
	// +kubebuilder:validation:Enum=virtio;sata;scsi
	// +optional
	Bus string `json:"bus,omitempty"`
	// The serial number that the guest sees for the disk.
	// +kubebuilder:validation:MaxLength=36
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]+$`
	// +optional
	Serial string `json:"serial,omitempty"`
}

// A CD drive of a VM.
type VMCDROM struct {
	// The name of the ISO image in the drive.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	ImageRef string `json:"imageRef"`
}

// A network interface of a VM.
type VMNetwork struct {
	// The Subnet of the interface.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	SubnetRef string `json:"subnetRef"`
	// The SecurityGroups that filter the traffic of the interface.
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=63
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +optional
	// +listType=set
	SecurityGroups []string `json:"securityGroups,omitempty"`
	// The ElasticIP that gives the interface a public address.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +optional
	ElasticIPRef string `json:"elasticIPRef,omitempty"`
	// A fixed MAC address. Empty means one is assigned.
	// +kubebuilder:validation:Pattern=`^([0-9a-fA-F]{2}:){5}[0-9a-fA-F]{2}$`
	// +optional
	MACAddress string `json:"macAddress,omitempty"`
	// A fixed IP address in the Subnet. Empty means one is assigned.
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:XValidation:rule="isIP(self) && ip(self).family() == 4",message="address must be an IPv4 address"
	// +optional
	Address string `json:"address,omitempty"`
	// Whether the interface may only send from its own MAC and IP addresses.
	// +optional
	PortSecurity *bool `json:"portSecurity,omitempty"`
}

// The cloud-init data of a VM.
// +kubebuilder:validation:XValidation:rule="!has(self.secretRef) || (!has(self.userData) && !has(self.networkData))",message="secretRef excludes userData and networkData"
type VMCloudInit struct {
	// The cloud-init user data.
	// +kubebuilder:validation:MaxLength=65536
	// +optional
	UserData string `json:"userData,omitempty"`
	// The cloud-init network configuration.
	// +kubebuilder:validation:MaxLength=65536
	// +optional
	NetworkData string `json:"networkData,omitempty"`
	// The name of a Secret that holds the cloud-init data.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +optional
	SecretRef string `json:"secretRef,omitempty"`
}

// A host device that a VM gets.
type VMHostDevice struct {
	// The name of the claim of the device.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9]([-A-Za-z0-9._/]*[A-Za-z0-9])?$`
	ClaimRef string `json:"claimRef"`
}

// The firmware settings of a VM.
// +kubebuilder:validation:XValidation:rule="!(has(self.secureBoot) && self.secureBoot) || (has(self.uefi) && self.uefi)",message="secureBoot requires uefi"
type VMFirmware struct {
	// Boot with UEFI instead of BIOS.
	// +optional
	UEFI bool `json:"uefi,omitempty"`
	// Turn on UEFI secure boot.
	// +optional
	SecureBoot bool `json:"secureBoot,omitempty"`
	// Give the VM a virtual TPM.
	// +optional
	TPM bool `json:"tpm,omitempty"`
	// The SMBIOS UUID that the guest sees.
	// +kubebuilder:validation:Pattern=`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`
	// +optional
	UUID string `json:"uuid,omitempty"`
	// The SMBIOS serial number that the guest sees.
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]+$`
	// +optional
	Serial string `json:"serial,omitempty"`
}

// The CPU settings of a VM.
type VMCPU struct {
	// Pin each vCPU to its own host CPU.
	// +optional
	Dedicated bool `json:"dedicated,omitempty"`
	// The CPU model that the guest sees.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]{1,64}$`
	// +optional
	Model string `json:"model,omitempty"`
}

// Limits on the hosts that may run a VM.
type VMScheduling struct {
	// The labels that the host must have.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`
	// +optional
	Affinity *corev1.Affinity `json:"affinity,omitempty"`
}

// The CPU and memory of a VM.
type VMCompute struct {
	// The number of vCPUs.
	// +kubebuilder:validation:Minimum=1
	Cores int32 `json:"cores"`
	// The memory in MiB.
	// +kubebuilder:validation:Minimum=128
	MemoryMiB int32 `json:"memoryMiB"`
}

// The wanted state of the virtual machine.
// +kubebuilder:validation:XValidation:rule="!has(self.image) || self.image.name.matches('^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$')",message="image.name must be a DNS subdomain"
// +kubebuilder:validation:XValidation:rule="has(self.compute) != has(self.instanceType)",message="exactly one of compute and instanceType is required"
// +kubebuilder:validation:XValidation:rule="!has(self.rootDisk.volumeRef) || !has(self.image)",message="image and rootDisk.volumeRef exclude each other"
// +kubebuilder:validation:XValidation:rule="!has(self.rootDisk.volumeRef) || !has(self.disks) || !self.disks.exists(d, d.volumeRef == self.rootDisk.volumeRef)",message="the root volume cannot also be listed in disks"
// +kubebuilder:validation:XValidation:rule="has(self.rootDisk.volumeRef) == has(oldSelf.rootDisk.volumeRef)",message="rootDisk.volumeRef cannot be added or removed"
// +kubebuilder:validation:XValidation:rule="!has(self.rootDisk.volumeRef) || !has(oldSelf.rootDisk.volumeRef) || self.rootDisk.volumeRef == oldSelf.rootDisk.volumeRef || (has(self.running) && !self.running)",message="rootDisk.volumeRef can change only while the virtual machine is stopped"
// +kubebuilder:validation:XValidation:rule="(has(self.firmware) && has(self.firmware.uuid)) == (has(oldSelf.firmware) && has(oldSelf.firmware.uuid)) && (!(has(self.firmware) && has(self.firmware.uuid)) || self.firmware.uuid == oldSelf.firmware.uuid)",message="firmware.uuid is immutable"
// +kubebuilder:validation:XValidation:rule="(has(self.firmware) && has(self.firmware.serial)) == (has(oldSelf.firmware) && has(oldSelf.firmware.serial)) && (!(has(self.firmware) && has(self.firmware.serial)) || self.firmware.serial == oldSelf.firmware.serial)",message="firmware.serial is immutable"
type VirtualMachineSpec struct {
	// The name of the instance type that sets CPU and memory. Set it or compute.
	// +kubebuilder:validation:MinLength=1
	// +optional
	InstanceType string `json:"instanceType,omitempty"`
	// The CPU and memory, instead of an instance type.
	// +optional
	Compute *VMCompute `json:"compute,omitempty"`
	// The preference that sets defaults for the guest operating system.
	// +optional
	Preference string `json:"preference,omitempty"`
	// The image that the root disk is made from.
	// +optional
	Image *ImageRef `json:"image,omitempty"`
	// The boot disk.
	RootDisk VMRootDisk `json:"rootDisk"`
	// The data disks.
	// +kubebuilder:validation:MaxItems=24
	// +kubebuilder:validation:XValidation:rule="self.all(a, self.exists_one(b, b.volumeRef == a.volumeRef))",message="a volume can be listed once"
	// +optional
	// +listType=atomic
	Disks []VMDisk `json:"disks,omitempty"`
	// The CD drives.
	// +kubebuilder:validation:MaxItems=4
	// +optional
	// +listType=atomic
	CDROMs []VMCDROM `json:"cdroms,omitempty"`
	// The network interfaces.
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:XValidation:rule="self.all(a, self.exists_one(b, b.subnetRef == a.subnetRef))",message="a subnet can be attached once"
	// +kubebuilder:validation:XValidation:rule="self.all(n, oldSelf.all(o, o.subnetRef != n.subnetRef || (has(o.address) == has(n.address) && (!has(n.address) || n.address == o.address))))",message="address is immutable"
	// +optional
	// +listType=atomic
	Networks []VMNetwork `json:"networks,omitempty"`
	// The data that cloud-init reads at boot.
	// +optional
	CloudInit *VMCloudInit `json:"cloudInit,omitempty"`
	// The names of the SSHKeys that the guest accepts.
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +optional
	// +listType=set
	SSHKeys []string `json:"sshKeys,omitempty"`
	// Whether the VM is on.
	// +kubebuilder:default=true
	// +optional
	Running bool `json:"running"`
	// What happens to the VM when its host is drained: LiveMigrate, LiveMigrateIfPossible or None.
	// +kubebuilder:validation:Enum=LiveMigrate;LiveMigrateIfPossible;None
	// +optional
	EvictionStrategy string `json:"evictionStrategy,omitempty"`
	// The host devices that the VM gets.
	// +kubebuilder:validation:MaxItems=8
	// +optional
	// +listType=atomic
	HostDevices []VMHostDevice `json:"hostDevices,omitempty"`
	// The firmware settings.
	// +optional
	Firmware *VMFirmware `json:"firmware,omitempty"`
	// The CPU model and pinning.
	// +optional
	CPU *VMCPU `json:"cpu,omitempty"`
	// Limits on the hosts that may run the VM.
	// +optional
	Scheduling *VMScheduling `json:"scheduling,omitempty"`
}

// The address of a network interface.
type VMAddress struct {
	// The Subnet of the interface.
	Subnet string `json:"subnet"`
	// The IP address.
	IP string `json:"ip"`
	// The MAC address.
	// +optional
	MAC string `json:"mac,omitempty"`
}

// What the guest agent reports.
type VMGuestAgent struct {
	// The version of the guest agent.
	// +optional
	Version string `json:"version,omitempty"`
	// The operating system of the guest.
	// +optional
	OS string `json:"os,omitempty"`
	// The host name of the guest.
	// +optional
	Hostname string `json:"hostname,omitempty"`
}

// The API paths of the consoles of a VM.
type VMConsole struct {
	// The path of the VNC console.
	// +optional
	VNCPath string `json:"vncPath,omitempty"`
	// The path of the serial console.
	// +optional
	SerialPath string `json:"serialPath,omitempty"`
}

// The last live migration of a VM.
type VMMigration struct {
	// The name of the migration.
	Name string `json:"name"`
	// The phase of the migration.
	Phase string `json:"phase"`
	// When the migration began.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	// Details of the migration, such as why it failed.
	// +optional
	Message string `json:"message,omitempty"`
}

// The observed state of the virtual machine.
type VirtualMachineStatus struct {
	CommonStatus `json:",inline"`
	// Stopped, Starting, Running, Migrating, Stopping or Failed.
	// +kubebuilder:validation:Enum=Stopped;Starting;Running;Migrating;Stopping;Failed
	// +optional
	Phase string `json:"phase,omitempty"`
	// The host that runs the VM.
	// +optional
	Node string `json:"node,omitempty"`
	// The addresses of the network interfaces.
	// +optional
	// +listType=atomic
	Addresses []VMAddress `json:"addresses,omitempty"`
	// The public address of the VM.
	// +optional
	ElasticIP string `json:"elasticIP,omitempty"`
	// What the guest agent reports.
	// +optional
	GuestAgent *VMGuestAgent `json:"guestAgent,omitempty"`
	// The API paths of the consoles.
	// +optional
	Console *VMConsole `json:"console,omitempty"`
	// The last live migration.
	// +optional
	Migration *VMMigration `json:"migration,omitempty"`
}

// A virtual machine of a project.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=bvm
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 52",message="the name must have at most 52 characters"
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label"
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.instanceType`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.status.node`
// +kubebuilder:printcolumn:name="Address",type=string,JSONPath=`.status.addresses[0].ip`
// +kubebuilder:printcolumn:name="Elastic IP",type=string,JSONPath=`.status.elasticIP`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type VirtualMachine struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              VirtualMachineSpec   `json:"spec"`
	Status            VirtualMachineStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type VirtualMachineList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VirtualMachine `json:"items"`
}

// Where the first content of a volume comes from.
// +kubebuilder:validation:XValidation:rule="[has(self.image), has(self.snapshotRef), has(self.volumeRef)].filter(set, set).size() <= 1",message="at most one source must be set"
// +kubebuilder:validation:XValidation:rule="!has(self.image) || self.image.name.matches('^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$')",message="image.name must be a DNS subdomain"
type VolumeDataSource struct {
	// An image to copy.
	// +optional
	Image *ImageRef `json:"image,omitempty"`
	// A VolumeSnapshot to restore.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +optional
	SnapshotRef string `json:"snapshotRef,omitempty"`
	// A Volume to clone.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +optional
	VolumeRef string `json:"volumeRef,omitempty"`
}

// The wanted state of the volume.
type VolumeSpec struct {
	// The size in GiB.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:XValidation:rule="self >= oldSelf",message="sizeGi can only grow"
	SizeGi int32 `json:"sizeGi"`
	// The storage class of the volume.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="storageClass is immutable"
	// +optional
	StorageClass string `json:"storageClass,omitempty"`
	// The first content of the volume. Empty means a blank volume.
	// +optional
	Source *VolumeDataSource `json:"source,omitempty"`
	// The disk bus that the volume uses in a VM: virtio, sata or scsi.
	// +kubebuilder:validation:Enum=virtio;sata;scsi
	// +kubebuilder:default=virtio
	// +optional
	Bus string `json:"bus,omitempty"`
}

// The observed state of the volume.
type VolumeStatus struct {
	CommonStatus `json:",inline"`
	// Pending, Available, InUse, Resizing or Failed.
	// +optional
	Phase string `json:"phase,omitempty"`
	// The VM that uses the volume.
	// +optional
	AttachedTo string `json:"attachedTo,omitempty"`
	// The size in GiB that the storage provides.
	// +optional
	ActualSizeGi int32 `json:"actualSizeGi,omitempty"`
}

// A block storage volume of a project.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=vol
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Size",type=integer,JSONPath=`.spec.sizeGi`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Attached To",type=string,JSONPath=`.status.attachedTo`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Volume struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              VolumeSpec   `json:"spec"`
	Status            VolumeStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type VolumeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Volume `json:"items"`
}

// The wanted state of the snapshot.
type VolumeSnapshotSpec struct {
	// The Volume to copy.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="volumeRef is immutable"
	VolumeRef string `json:"volumeRef"`
	// How long to keep the snapshot.
	// +optional
	Retention *metav1.Duration `json:"retention,omitempty"`
}

// The observed state of the snapshot.
type VolumeSnapshotStatus struct {
	CommonStatus `json:",inline"`
	// Pending, Ready or Failed.
	// +optional
	Phase string `json:"phase,omitempty"`
	// The size of the snapshot in bytes.
	// +optional
	SizeBytes int64 `json:"sizeBytes,omitempty"`
}

// A point-in-time copy of a Volume.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=volsnap
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Volume",type=string,JSONPath=`.spec.volumeRef`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Bytes",type=integer,JSONPath=`.status.sizeBytes`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type VolumeSnapshot struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              VolumeSnapshotSpec   `json:"spec"`
	Status            VolumeSnapshotStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type VolumeSnapshotList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VolumeSnapshot `json:"items"`
}

// The wanted state of the SSH key.
type SSHKeySpec struct {
	// The public key in the OpenSSH format.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=16384
	// +kubebuilder:validation:Pattern=`^[^\r\n]+$`
	PublicKey string `json:"publicKey"`
}

// The observed state of the SSH key.
type SSHKeyStatus struct {
	CommonStatus `json:",inline"`
}

// A public SSH key that VMs accept.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type SSHKey struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              SSHKeySpec   `json:"spec"`
	Status            SSHKeyStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type SSHKeyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SSHKey `json:"items"`
}

func init() {
	SchemeBuilder.Register(&VirtualMachine{}, &VirtualMachineList{}, &Volume{}, &VolumeList{}, &VolumeSnapshot{}, &VolumeSnapshotList{}, &SSHKey{}, &SSHKeyList{})
}
