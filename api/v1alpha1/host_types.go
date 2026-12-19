package v1alpha1

import (
	"slices"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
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
	ConditionRebootPending      = "RebootPending"
	ConditionTenantLegsPresent  = "TenantLegsPresent"
	ConditionFenced             = "Fenced"
	ConditionBMCVerified        = "BMCVerified"
	// ConditionNMStateAvailable tells, on a managed host, whether the
	// nmstate handler can run: it needs an active NetworkManager.
	ConditionNMStateAvailable = "NMStateAvailable"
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
	LabelManaged = "bedrock.cloudyfolks.io/managed"
	// LabelNetworkManager is "true" on the Node of a host whose agent
	// reports an active NetworkManager. The nmstate handler runs only on
	// Nodes with it and with LabelManaged.
	LabelNetworkManager  = "bedrock.cloudyfolks.io/network-manager"
	AgentFieldManager    = "bedrock-agent"
	OperatorFieldManager = "bedrock-operator"
)

func AllRoles() []string {
	return []string{RoleControlPlane, RoleCephOSD, RoleFabricGateway, RoleWorkload}
}

func ValidRole(role string) bool {
	return slices.Contains(AllRoles(), role)
}

type ManagementSpec struct {
	// +kubebuilder:default=false
	Enabled bool `json:"enabled"`
}

type HostNetworkSpec struct {
	// +kubebuilder:pruning:PreserveUnknownFields
	// +optional
	NMState *apiextensionsv1.JSON `json:"nmstate,omitempty"`
}

type HostStorageSpec struct {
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

type HostSpec struct {
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:Enum=control-plane;ceph-osd;fabric-gateway;workload
	Roles []string `json:"roles"`
	// +optional
	Management ManagementSpec `json:"management,omitempty"`
	// +optional
	MaintenanceWindow string `json:"maintenanceWindow,omitempty"`
	// Maintenance asks the operator to take the host out of service: it
	// refuses while that would break the cluster, otherwise it cordons the
	// Node, sets noout on the OSDs of the host, live-migrates its VMs and
	// drains its other pods (condition MaintenanceMode). false brings the
	// host back. See docs/maintenance.md.
	// +optional
	Maintenance bool `json:"maintenance,omitempty"`
	// +optional
	Network HostNetworkSpec `json:"network,omitempty"`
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
	// +optional
	// +listType=map
	// +listMapKey=path
	Devices []DeviceProbe `json:"devices,omitempty"`
}

type CPUInfo struct {
	Model   string `json:"model,omitempty"`
	Cores   int32  `json:"cores,omitempty"`
	Threads int32  `json:"threads,omitempty"`
	Sockets int32  `json:"sockets,omitempty"`
}

type DiskInfo struct {
	Path       string `json:"path"`
	Model      string `json:"model,omitempty"`
	Serial     string `json:"serial,omitempty"`
	SizeBytes  int64  `json:"sizeBytes"`
	Rotational bool   `json:"rotational"`
	WWN        string `json:"wwn,omitempty"`
	InUseBy    string `json:"inUseBy,omitempty"`
}

type NICInfo struct {
	Name       string `json:"name"`
	MAC        string `json:"mac"`
	SpeedMbps  int32  `json:"speedMbps,omitempty"`
	Link       bool   `json:"link"`
	PCIAddress string `json:"pciAddress,omitempty"`
	Driver     string `json:"driver,omitempty"`
}

type LinkInfo struct {
	Name      string   `json:"name"`
	MTU       int32    `json:"mtu"`
	Addresses []string `json:"addresses,omitempty"`
}

type PCIInfo struct {
	Address    string `json:"address"`
	Vendor     string `json:"vendor"`
	Device     string `json:"device"`
	Class      string `json:"class"`
	IOMMUGroup int32  `json:"iommuGroup,omitempty"`
	Driver     string `json:"driver,omitempty"`
}

type FirmwareInfo struct {
	BIOS string `json:"bios,omitempty"`
	// SystemUUID is the SMBIOS system UUID (/sys/class/dmi/id/product_uuid).
	// The operator compares it with the Redfish UUID of the BMC.
	SystemUUID string `json:"systemUUID,omitempty"`
	Kernel     string `json:"kernel,omitempty"`
	OS         string `json:"os,omitempty"`
	OSVersion  string `json:"osVersion,omitempty"`
}

type Inventory struct {
	// +optional
	CPU CPUInfo `json:"cpu,omitempty"`
	// +optional
	MemoryBytes int64 `json:"memoryBytes,omitempty"`
	// +optional
	Disks []DiskInfo `json:"disks,omitempty"`
	// +optional
	NICs []NICInfo `json:"nics,omitempty"`
	// +optional
	Links []LinkInfo `json:"links,omitempty"`
	// +optional
	PCI []PCIInfo `json:"pci,omitempty"`
	// +optional
	Firmware FirmwareInfo `json:"firmware,omitempty"`
	// NetworkManager is true when NetworkManager.service is active. The
	// nmstate handler needs it and runs only on such hosts.
	// +optional
	NetworkManager bool `json:"networkManager,omitempty"`
}

type StepResult struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Message string `json:"message,omitempty"`
}

type AppliedConfig struct {
	// +optional
	Generation int64 `json:"generation,omitempty"`
	// +optional
	Steps []StepResult `json:"steps,omitempty"`
}

type DepotBundle struct {
	Version string `json:"version"`
	Arch    string `json:"arch"`
	Bytes   int64  `json:"bytes"`
}

type DepotStatus struct {
	URL string `json:"url"`
	// +optional
	Bundles []DepotBundle `json:"bundles,omitempty"`
}

type HostChecks struct {
	// +optional
	TimeSynced bool `json:"timeSynced,omitempty"`
	// +optional
	VarLibFreeBytes int64 `json:"varLibFreeBytes,omitempty"`
	// +optional
	VarLibSizeBytes int64 `json:"varLibSizeBytes,omitempty"`
	// +optional
	CertificatesNotAfter *metav1.Time `json:"certificatesNotAfter,omitempty"`
	// RenewableCertificatesNotAfter is the earliest expiry among the k0s
	// certificates that a restart of k0s renews: the leaf certificates that
	// the k0s CAs (kubernetes-ca, kubernetes-front-proxy-ca, etcd-ca) sign.
	// Not the CAs, and not the kubelet certificates, which the kubelet
	// rotates on its own. Only controllers have them.
	// +optional
	RenewableCertificatesNotAfter *metav1.Time `json:"renewableCertificatesNotAfter,omitempty"`
	// +optional
	EtcdMembers int32 `json:"etcdMembers,omitempty"`
	// +optional
	EtcdHealthy bool `json:"etcdHealthy,omitempty"`
	// +optional
	KVM *bool `json:"kvm,omitempty"`
	// +optional
	ImagesBytes int64 `json:"imagesBytes,omitempty"`
}

type RestoreStatus struct {
	Backup      string      `json:"backup"`
	CompletedAt metav1.Time `json:"completedAt"`
}

type AuthnFilesStatus struct {
	// +optional
	Hash string `json:"hash,omitempty"`
	// +optional
	WrittenAt *metav1.Time `json:"writtenAt,omitempty"`
	// +optional
	WebhookRestartPending bool `json:"webhookRestartPending,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
}

type EncryptionFileStatus struct {
	// +optional
	Hash string `json:"hash,omitempty"`
	// +optional
	RestartPending bool `json:"restartPending,omitempty"`
	// +optional
	FailedHash string `json:"failedHash,omitempty"`
	// +optional
	HandledGrant string `json:"handledGrant,omitempty"`
}

// HostFencingStatus is the progress of a fence of the host. The operator
// writes each step here before it acts, so a new operator leader resumes.
type HostFencingStatus struct {
	// +kubebuilder:validation:Enum=Suspected;AwaitingConfirmation;PoweringOff;Isolating;Fenced;Recovering;Failed
	Phase string `json:"phase"`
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

type HostStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// +optional
	Inventory Inventory `json:"inventory,omitempty"`
	// Storage is the probe of spec.storage.devices by the agent. The
	// operator gives a device to Rook only when the probe is clean, or when
	// the CephCluster has the device already (condition
	// StorageDevicesAccepted).
	// +optional
	Storage *HostStorageStatus `json:"storage,omitempty"`
	// +optional
	Applied *AppliedConfig `json:"applied,omitempty"`
	// +optional
	KubernetesVersion string `json:"kubernetesVersion,omitempty"`
	// +optional
	AgentVersion string `json:"agentVersion,omitempty"`
	// +optional
	K0sVersion string `json:"k0sVersion,omitempty"`
	// +optional
	Hostname string `json:"hostname,omitempty"`
	// +optional
	Depot *DepotStatus `json:"depot,omitempty"`
	// +optional
	Checks *HostChecks `json:"checks,omitempty"`
	// +optional
	Restore *RestoreStatus `json:"restore,omitempty"`
	// +optional
	Authn *AuthnFilesStatus `json:"authn,omitempty"`
	// +optional
	Encryption *EncryptionFileStatus `json:"encryption,omitempty"`
	// +optional
	ReportedAt *metav1.Time `json:"reportedAt,omitempty"`
	// +optional
	Fencing *HostFencingStatus `json:"fencing,omitempty"`
	// Maintenance is the progress of the maintenance of the host
	// (spec.maintenance).
	// +optional
	Maintenance *HostMaintenanceStatus `json:"maintenance,omitempty"`
	// BMCCheckedAt is the last identity check of the BMC.
	// +optional
	BMCCheckedAt *metav1.Time `json:"bmcCheckedAt,omitempty"`
	// RebootGate is the check of the operator, right before kured reboots
	// the host: Ceph HEALTH_OK now (or degraded only by the drain of this
	// host) and no other host down, cordoned or fenced. bedrock reboot-gate
	// waits for a check made after it started.
	// +optional
	RebootGate *RebootGateStatus `json:"rebootGate,omitempty"`
	// RebootRequired is true while /var/run/reboot-required exists on a
	// managed host, as its agent reports.
	// +optional
	RebootRequired bool `json:"rebootRequired,omitempty"`
	// RebootPrecheck is the check of the operator while the host needs a
	// reboot, before kured takes its lock and drains the host: Ceph
	// HEALTH_OK with every PG active+clean, no other host down, cordoned or
	// fenced, and the host itself not fenced. kured's sentinel command,
	// bedrock reboot-gate --check, reports a pending reboot only after a
	// check made after it started allows it.
	// +optional
	RebootPrecheck *RebootGateStatus `json:"rebootPrecheck,omitempty"`
}

// RebootGateStatus is one check of the reboot gate of a host.
type RebootGateStatus struct {
	// Allowed is true when the host may reboot now.
	Allowed bool `json:"allowed"`
	// CheckedAt is the time of the check.
	CheckedAt metav1.Time `json:"checkedAt"`
	// Message says why the reboot waits.
	// +optional
	Message string `json:"message,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Roles",type=string,JSONPath=`.spec.roles`
// +kubebuilder:printcolumn:name="Managed",type=boolean,JSONPath=`.spec.management.enabled`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Fencing",type=string,JSONPath=`.status.fencing.phase`
// +kubebuilder:printcolumn:name="Maintenance",type=string,JSONPath=`.status.maintenance.phase`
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
