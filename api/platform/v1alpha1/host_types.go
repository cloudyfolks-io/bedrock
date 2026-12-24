package v1alpha1

import (
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	RoleControlPlane  = "control-plane"
	RoleCephOSD       = "ceph-osd"
	RoleFabricGateway = "fabric-gateway"
	RoleWorkload      = "workload"

	ConditionManagementApplied  = "ManagementApplied"
	ConditionImagesImported     = "ImagesImported"
	ConditionEtcdOffClusterCopy = "EtcdOffClusterCopy"
	ConditionMaintenanceMode    = "MaintenanceMode"
	ConditionTenantLegsPresent  = "TenantLegsPresent"
	ConditionFenced             = "Fenced"
	ConditionBMCVerified        = "BMCVerified"
	ConditionIOLimitsApplied    = "IOLimitsApplied"
	// ConditionStorageDevicesAccepted tells, on a host with the ceph-osd
	// role and storage devices, whether the operator gives every device of
	// spec.storage.devices to Rook. The operator leaves out a device that
	// the agent has not probed yet or that holds an old signature.
	ConditionStorageDevicesAccepted = "StorageDevicesAccepted"

	// ReasonImagesImporting of ImagesImported: k0s still imports the images
	// of the bundle that bedrock join gave it. The node keeps the taint
	// bedrock.cloudyfolks.io/images-importing meanwhile.
	ReasonImagesImporting = "Importing"
)

// Reasons of the StorageDevicesAccepted condition.
const (
	ReasonDevicesAccepted = "Accepted"
	// ReasonDeviceNotProbed: the agent of the host has not reported a probe
	// of the device yet.
	ReasonDeviceNotProbed = "DeviceNotProbed"
	// ReasonDeviceProbeFailed: the agent could not probe the device.
	ReasonDeviceProbeFailed = "DeviceProbeFailed"
	// ReasonDeviceNotClean: the device holds a signature or a copy of a
	// BlueStore label, the checks of bedrock init refuse it too.
	ReasonDeviceNotClean = "DeviceNotClean"
)

// Fencing phases of HostFencingStatus.Phase.
const (
	FencePhaseSuspected            = "Suspected"
	FencePhaseAwaitingConfirmation = "AwaitingConfirmation"
	FencePhasePoweringOff          = "PoweringOff"
	FencePhaseIsolating            = "Isolating"
	FencePhaseFenced               = "Fenced"
	FencePhaseRecovering           = "Recovering"
	FencePhaseFailed               = "Failed"
)

// Maintenance phases of HostMaintenanceStatus.Phase.
const (
	// MaintenancePhaseEntering: the checks passed; the operator cordons the
	// Node, sets noout on the OSDs of the host, live-migrates its VMs and
	// drains its other pods.
	MaintenancePhaseEntering = "Entering"
	// MaintenancePhaseInMaintenance: the host runs no workload but its
	// DaemonSet pods; it may be powered off or rebooted.
	MaintenancePhaseInMaintenance = "InMaintenance"
	// MaintenancePhaseLeaving: spec.maintenance is false again; the operator
	// uncordons the Node, clears noout once the OSDs of the host are up and
	// waits for Ceph to recover.
	MaintenancePhaseLeaving = "Leaving"
)

// Reasons of the MaintenanceMode condition.
const (
	ReasonMaintenanceRefused  = "MaintenanceRefused"
	ReasonEnteringMaintenance = "EnteringMaintenance"
	ReasonInMaintenance       = "InMaintenance"
	ReasonLeavingMaintenance  = "LeavingMaintenance"
	ReasonNotInMaintenance    = "NotInMaintenance"
)

// Annotations on a Host that ask the operator for a fencing action. The
// values are RFC 3339 times; bedrock node fence and bedrock node unfence
// write them.
const (
	AnnotationFenceConfirmedOff = "bedrock.cloudyfolks.io/fence-confirmed-off"
	AnnotationFenceConfirmedBy  = "bedrock.cloudyfolks.io/fence-confirmed-by"
	AnnotationFenceRequested    = "bedrock.cloudyfolks.io/fence-requested"
	AnnotationUnfence           = "bedrock.cloudyfolks.io/unfence"
)

const (
	LabelManaged         = "bedrock.cloudyfolks.io/managed"
	AgentFieldManager    = "bedrock-agent"
	OperatorFieldManager = "bedrock-operator"
)

func AllRoles() []string {
	return []string{RoleControlPlane, RoleCephOSD, RoleFabricGateway, RoleWorkload}
}

func ValidRole(role string) bool {
	return slices.Contains(AllRoles(), role)
}

// Whether Bedrock manages the operating system of the host.
type ManagementSpec struct {
	// Turn management on.
	// +kubebuilder:default=false
	Enabled bool `json:"enabled"`
}

// The storage of a host.
type HostStorageSpec struct {
	// The devices that Ceph uses.
	// +optional
	Devices []string `json:"devices,omitempty"`
}

// BMCSpec is the Redfish service of the host's baseboard management
// controller. The operator uses it to power off a dead host before it
// restarts the host's VMs elsewhere.
type BMCSpec struct {
	// Address is the Redfish service root, https://<bmc> or http://<bmc>.
	// +kubebuilder:validation:MinLength=1
	Address string `json:"address"`
	// SecretRef names a Secret in bedrock-system with the keys username and
	// password, and optionally ca.crt.
	// +kubebuilder:validation:MinLength=1
	SecretRef string `json:"secretRef"`
	// SystemID is the Id of the Redfish ComputerSystem. Empty means the only
	// member of /redfish/v1/Systems.
	// +optional
	SystemID string `json:"systemID,omitempty"`
	// InsecureSkipVerify accepts any TLS certificate of the BMC.
	// +optional
	InsecureSkipVerify bool `json:"insecureSkipVerify,omitempty"`
}

// The wanted state of a host.
type HostSpec struct {
	// What the host does: control-plane, ceph-osd, fabric-gateway, workload.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:Enum=control-plane;ceph-osd;fabric-gateway;workload
	Roles []string `json:"roles"`
	// Whether Bedrock manages the operating system.
	// +optional
	Management ManagementSpec `json:"management,omitempty"`
	// MaintenanceWindow limits automatic k0s certificate renewal to the
	// given days and times (for example, "Sun 02:00-04:00").
	// +optional
	MaintenanceWindow string `json:"maintenanceWindow,omitempty"`
	// Maintenance asks the operator to take the host out of service: it
	// refuses while that would break the cluster, otherwise it cordons the
	// Node, sets noout on the OSDs of the host, live-migrates its VMs and
	// drains its other pods (condition MaintenanceMode). false brings the
	// host back. See docs/maintenance.md.
	// +optional
	Maintenance bool `json:"maintenance,omitempty"`
	// The devices for Ceph.
	// +optional
	Storage HostStorageSpec `json:"storage,omitempty"`
	// +optional
	BMC *BMCSpec `json:"bmc,omitempty"`
}

// DeviceProbe is what the agent found on a device of spec.storage.devices,
// with the probe of bedrock init: blkid and the copies of a BlueStore label.
type DeviceProbe struct {
	// Path is the device as spec.storage.devices names it.
	Path string `json:"path"`
	// Block is true for a block device.
	// +optional
	Block bool `json:"block,omitempty"`
	// Signature is the type that blkid reports, such as ceph_bluestore,
	// LVM2_member, a partition table or a file system.
	// +optional
	Signature string `json:"signature,omitempty"`
	// CephFSID is the fsid of the Ceph cluster in the BlueStore label or the
	// LVM tags of the device.
	// +optional
	CephFSID string `json:"cephFSID,omitempty"`
	// BlueStoreCopyAt is the offset of a copy of a BlueStore label, such as
	// "1 GiB", on a device without a signature at its start.
	// +optional
	BlueStoreCopyAt string `json:"blueStoreCopyAt,omitempty"`
	// Error says why the probe failed.
	// +optional
	Error string `json:"error,omitempty"`
	// ProbedAt is when the agent found this result. A clean device is
	// probed once: Rook writes BlueStore on it afterwards. Another result is
	// probed again at each report, so a wiped device is seen.
	ProbedAt metav1.Time `json:"probedAt"`
}

// HostStorageStatus is what the agent found on the storage devices.
type HostStorageStatus struct {
	// The probe of each device.
	// +optional
	// +listType=map
	// +listMapKey=path
	Devices []DeviceProbe `json:"devices,omitempty"`
}

// The CPUs of a host.
type CPUInfo struct {
	// The CPU model.
	Model string `json:"model,omitempty"`
	// The physical cores.
	Cores int32 `json:"cores,omitempty"`
	// The hardware threads.
	Threads int32 `json:"threads,omitempty"`
	// The sockets.
	Sockets int32 `json:"sockets,omitempty"`
}

// A disk of a host.
type DiskInfo struct {
	// The device path.
	Path string `json:"path"`
	// The disk model.
	Model string `json:"model,omitempty"`
	// The serial number.
	Serial string `json:"serial,omitempty"`
	// The size in bytes.
	SizeBytes int64 `json:"sizeBytes"`
	// Whether the disk spins.
	Rotational bool `json:"rotational"`
	// The World Wide Name.
	WWN string `json:"wwn,omitempty"`
	// What uses the disk.
	InUseBy string `json:"inUseBy,omitempty"`
}

// A network card of a host.
type NICInfo struct {
	// The interface name.
	Name string `json:"name"`
	// The MAC address.
	MAC string `json:"mac"`
	// The link speed in Mbit/s.
	SpeedMbps int32 `json:"speedMbps,omitempty"`
	// Whether the link is up.
	Link bool `json:"link"`
	// The PCI address.
	PCIAddress string `json:"pciAddress,omitempty"`
	// The kernel driver.
	Driver string `json:"driver,omitempty"`
}

// A network link of a host.
type LinkInfo struct {
	// The link name.
	Name string `json:"name"`
	// The MTU.
	MTU int32 `json:"mtu"`
	// The IP addresses.
	Addresses []string `json:"addresses,omitempty"`
}

// A PCI device of a host.
type PCIInfo struct {
	// The PCI address.
	Address string `json:"address"`
	// The vendor ID.
	Vendor string `json:"vendor"`
	// The device ID.
	Device string `json:"device"`
	// The device class.
	Class string `json:"class"`
	// The IOMMU group.
	IOMMUGroup int32 `json:"iommuGroup,omitempty"`
	// The kernel driver.
	Driver string `json:"driver,omitempty"`
}

// The firmware and operating system of a host.
type FirmwareInfo struct {
	// The BIOS version.
	BIOS string `json:"bios,omitempty"`
	// SystemUUID is the SMBIOS system UUID (/sys/class/dmi/id/product_uuid).
	// The operator compares it with the Redfish UUID of the BMC.
	SystemUUID string `json:"systemUUID,omitempty"`
	// The kernel version.
	Kernel string `json:"kernel,omitempty"`
	// The operating system.
	OS string `json:"os,omitempty"`
	// The version of the operating system.
	OSVersion string `json:"osVersion,omitempty"`
}

// The hardware of a host.
type Inventory struct {
	// The CPUs.
	// +optional
	CPU CPUInfo `json:"cpu,omitempty"`
	// The memory in bytes.
	// +optional
	MemoryBytes int64 `json:"memoryBytes,omitempty"`
	// The disks.
	// +optional
	Disks []DiskInfo `json:"disks,omitempty"`
	// The network cards.
	// +optional
	NICs []NICInfo `json:"nics,omitempty"`
	// The network links.
	// +optional
	Links []LinkInfo `json:"links,omitempty"`
	// The PCI devices.
	// +optional
	PCI []PCIInfo `json:"pci,omitempty"`
	// The firmware and operating system.
	// +optional
	Firmware FirmwareInfo `json:"firmware,omitempty"`
}

// The result of a configuration step.
type StepResult struct {
	// The step.
	Name string `json:"name"`
	// The state of the step.
	State string `json:"state"`
	// Details, such as an error.
	Message string `json:"message,omitempty"`
}

// The configuration that the agent applied.
type AppliedConfig struct {
	// The result of each step.
	// +optional
	Steps []StepResult `json:"steps,omitempty"`
}

// Health values of a host.
type HostChecks struct {
	// Whether the clock is synchronized.
	// +optional
	TimeSynced bool `json:"timeSynced,omitempty"`
	// The free space of /var/lib.
	// +optional
	VarLibFreeBytes int64 `json:"varLibFreeBytes,omitempty"`
	// The size of /var/lib.
	// +optional
	VarLibSizeBytes int64 `json:"varLibSizeBytes,omitempty"`
	// The earliest expiry of the certificates.
	// +optional
	CertificatesNotAfter *metav1.Time `json:"certificatesNotAfter,omitempty"`
	// RenewableCertificatesNotAfter is the earliest expiry among the k0s
	// certificates that a restart of k0s renews: the leaf certificates that
	// the k0s CAs (kubernetes-ca, kubernetes-front-proxy-ca, etcd-ca) sign.
	// Not the CAs, and not the kubelet certificates, which the kubelet
	// rotates on its own. Only controllers have them.
	// +optional
	RenewableCertificatesNotAfter *metav1.Time `json:"renewableCertificatesNotAfter,omitempty"`
	// The number of etcd members.
	// +optional
	EtcdMembers int32 `json:"etcdMembers,omitempty"`
	// Whether etcd is healthy.
	// +optional
	EtcdHealthy bool `json:"etcdHealthy,omitempty"`
	// Whether hardware virtualization is available.
	// +optional
	KVM *bool `json:"kvm,omitempty"`
	// The space that container images use.
	// +optional
	ImagesBytes int64 `json:"imagesBytes,omitempty"`
}

// The sign-in configuration files of the API server.
type AuthnFilesStatus struct {
	// A digest of the files.
	// +optional
	Hash string `json:"hash,omitempty"`
	// When the files were written.
	// +optional
	WrittenAt *metav1.Time `json:"writtenAt,omitempty"`
	// Whether the webhook still has to restart.
	// +optional
	WebhookRestartPending bool `json:"webhookRestartPending,omitempty"`
	// Details, such as an error.
	// +optional
	Message string `json:"message,omitempty"`
}

// The encryption configuration file of the API server.
type EncryptionFileStatus struct {
	// A digest of the file.
	// +optional
	Hash string `json:"hash,omitempty"`
	// Whether the API server still has to restart.
	// +optional
	RestartPending bool `json:"restartPending,omitempty"`
	// A digest of a file that the API server did not accept.
	// +optional
	FailedHash string `json:"failedHash,omitempty"`
	// The last restart permission that was used.
	// +optional
	HandledGrant string `json:"handledGrant,omitempty"`
}

// HostFencingStatus is the progress of a fence of the host. The operator
// writes each step here before it acts, so a new operator leader resumes.
type HostFencingStatus struct {
	// Suspected, AwaitingConfirmation, PoweringOff, Isolating, Fenced, Recovering or Failed.
	// +kubebuilder:validation:Enum=Suspected;AwaitingConfirmation;PoweringOff;Isolating;Fenced;Recovering;Failed
	Phase string `json:"phase"`
	// What the fence waits for, or why it failed.
	// +optional
	Message string `json:"message,omitempty"`
	// SuspectedAt is when the operator first saw the Node not Ready.
	// +optional
	SuspectedAt *metav1.Time `json:"suspectedAt,omitempty"`
	// PowerOffAt is when the operator asked the BMC to power off.
	// +optional
	PowerOffAt *metav1.Time `json:"powerOffAt,omitempty"`
	// LeaseVersion is the resourceVersion of the Node Lease at PowerOffAt.
	// A renewal after the power-off means the BMC controls another machine.
	// +optional
	LeaseVersion string `json:"leaseVersion,omitempty"`
	// Failures counts the failed BMC attempts in a row.
	// +optional
	Failures int32 `json:"failures,omitempty"`
	// When the next BMC attempt runs.
	// +optional
	NextAttemptAt *metav1.Time `json:"nextAttemptAt,omitempty"`
	// ConfirmedAt is when the isolation was confirmed.
	// +optional
	ConfirmedAt *metav1.Time `json:"confirmedAt,omitempty"`
	// ConfirmedBy is bmc or the admin that confirmed the power-off.
	// +optional
	ConfirmedBy string `json:"confirmedBy,omitempty"`
	// BootID is the Node boot ID at the confirmation. The host is released
	// only after it reports another boot ID.
	// +optional
	BootID string `json:"bootID,omitempty"`
	// Blocklist lists the addresses that the operator added to the Ceph OSD
	// blocklist for this host.
	// +optional
	Blocklist []string `json:"blocklist,omitempty"`
	// Tainted is true while the operator holds the out-of-service taint.
	// +optional
	Tainted bool `json:"tainted,omitempty"`
}

// HostMaintenanceStatus is the progress of the maintenance of the host. The
// operator writes each step here before it acts, so a new operator leader
// resumes. It is absent while the host is not in maintenance, also while
// the checks refuse the maintenance.
type HostMaintenanceStatus struct {
	// Entering, InMaintenance or Leaving.
	// +kubebuilder:validation:Enum=Entering;InMaintenance;Leaving
	Phase string `json:"phase"`
	// StartedAt is when the checks passed and the operator began to enter
	// the maintenance.
	StartedAt metav1.Time `json:"startedAt"`
	// EnteredAt is when the host was drained and the maintenance complete.
	// +optional
	EnteredAt *metav1.Time `json:"enteredAt,omitempty"`
	// LeavingAt is when the operator began to leave the maintenance.
	// +optional
	LeavingAt *metav1.Time `json:"leavingAt,omitempty"`
	// NoOutOSDs are the OSDs of the host on which the operator set the
	// noout flag (ceph osd add-noout). Leaving clears it on these OSDs.
	// +optional
	NoOutOSDs []int32 `json:"noOutOSDs,omitempty"`
	// Migrated counts the VMs that live-migrated away from the host.
	// +optional
	Migrated int32 `json:"migrated,omitempty"`
}

// The state of a host.
type HostStatus struct {
	// The generation of the object that this status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// The conditions of the host, such as Ready.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// The hardware.
	// +optional
	Inventory Inventory `json:"inventory,omitempty"`
	// Storage is the probe of spec.storage.devices by the agent. The
	// operator gives a device to Rook only when the probe is clean, or when
	// the CephCluster has the device already (condition
	// StorageDevicesAccepted).
	// +optional
	Storage *HostStorageStatus `json:"storage,omitempty"`
	// The configuration that the agent applied.
	// +optional
	Applied *AppliedConfig `json:"applied,omitempty"`
	// The kubelet version.
	// +optional
	KubernetesVersion string `json:"kubernetesVersion,omitempty"`
	// The version of the Bedrock agent.
	// +optional
	AgentVersion string `json:"agentVersion,omitempty"`
	// The version of k0s.
	// +optional
	K0sVersion string `json:"k0sVersion,omitempty"`
	// The host name.
	// +optional
	Hostname string `json:"hostname,omitempty"`
	// Health values.
	// +optional
	Checks *HostChecks `json:"checks,omitempty"`
	// The sign-in configuration files.
	// +optional
	Authn *AuthnFilesStatus `json:"authn,omitempty"`
	// The encryption configuration file.
	// +optional
	Encryption *EncryptionFileStatus `json:"encryption,omitempty"`
	// When the agent last reported.
	// +optional
	ReportedAt *metav1.Time `json:"reportedAt,omitempty"`
	// OlderImages are the images that only older releases in the image
	// archive of the host name.
	// +optional
	// +listType=set
	OlderImages []string `json:"olderImages,omitempty"`
	// OlderImagesInUse are those of OlderImages that a container of the host
	// uses, with the pod of each. The host keeps their tarballs.
	// +optional
	// +listType=map
	// +listMapKey=image
	OlderImagesInUse []KeptImage `json:"olderImagesInUse,omitempty"`
	// +optional
	Fencing *HostFencingStatus `json:"fencing,omitempty"`
	// Maintenance is the progress of the maintenance of the host
	// (spec.maintenance).
	// +optional
	Maintenance *HostMaintenanceStatus `json:"maintenance,omitempty"`
	// BMCCheckedAt is the last identity check of the BMC.
	// +optional
	BMCCheckedAt *metav1.Time `json:"bmcCheckedAt,omitempty"`
}

// A server of the cluster.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Roles",type=string,JSONPath=`.spec.roles`
// +kubebuilder:printcolumn:name="Managed",type=boolean,JSONPath=`.spec.management.enabled`
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.status.agentVersion`
// +kubebuilder:printcolumn:name="K0s",type=string,JSONPath=`.status.k0sVersion`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Fencing",type=string,JSONPath=`.status.fencing.phase`
// +kubebuilder:printcolumn:name="Maintenance",type=string,JSONPath=`.status.maintenance.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Host struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              HostSpec   `json:"spec"`
	Status            HostStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type HostList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Host `json:"items"`
}

// InMaintenance tells whether the host is in maintenance: asked for, and
// entered (drained, cordoned, noout set).
func InMaintenance(host Host) bool {
	return host.Spec.Maintenance && host.Status.Maintenance != nil && host.Status.Maintenance.Phase == MaintenancePhaseInMaintenance
}

func HostHasRole(host Host, role string) bool {
	return slices.Contains(host.Spec.Roles, role)
}

func init() {
	SchemeBuilder.Register(&Host{}, &HostList{})
}
