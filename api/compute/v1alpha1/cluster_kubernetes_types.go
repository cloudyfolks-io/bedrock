package v1alpha1

import (
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	KubernetesClusterPhasePending      = "Pending"
	KubernetesClusterPhaseProvisioning = "Provisioning"
	KubernetesClusterPhaseReady        = "Ready"
	KubernetesClusterPhaseSuspended    = "Suspended"
	KubernetesClusterPhaseFailed       = "Failed"
	KubernetesClusterPhaseDeleting     = "Deleting"

	KubernetesClusterFieldManager = "bedrock-kubernetescluster"
	KubernetesClusterFinalizer    = "bedrock.cloudyfolks.io/kubernetescluster"

	// LabelKubernetesCluster names the KubernetesCluster of a worker VM. The
	// VM pod carries it too, for the spread of the workers.
	LabelKubernetesCluster = "bedrock.cloudyfolks.io/cluster"

	// WorkerSpreadPreferred places the workers on different hosts while
	// the hosts have room, and else on a shared host.
	WorkerSpreadPreferred = "Preferred"
	// WorkerSpreadRequired never places two workers of one cluster on one
	// host: a worker with no free host stays Pending.
	WorkerSpreadRequired = "Required"

	// ControlPlaneReplicasSingle runs the control plane as one pod with
	// kine on SQLite.
	ControlPlaneReplicasSingle int32 = 1
	// ControlPlaneReplicasHighlyAvailable runs three control plane pods and
	// a three-member etcd behind one API address.
	ControlPlaneReplicasHighlyAvailable int32 = 3
)

// The network of a Kubernetes cluster.
type KubernetesClusterNetwork struct {
	// The Subnet of the control plane and the workers.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:default=default
	// +optional
	SubnetRef string `json:"subnetRef,omitempty"`
	// The pod range of the cluster.
	// +kubebuilder:validation:MaxLength=18
	// +kubebuilder:validation:XValidation:rule="isCIDR(self) && cidr(self).ip().family() == 4",message="podCIDR must be an IPv4 CIDR"
	// +kubebuilder:default="100.64.0.0/16"
	// +optional
	PodCIDR string `json:"podCIDR,omitempty"`
	// The Service range of the cluster.
	// +kubebuilder:validation:MaxLength=18
	// +kubebuilder:validation:XValidation:rule="isCIDR(self) && cidr(self).ip().family() == 4",message="serviceCIDR must be an IPv4 CIDR"
	// +kubebuilder:default="100.65.0.0/16"
	// +optional
	ServiceCIDR string `json:"serviceCIDR,omitempty"`
}

// The control plane of a Kubernetes cluster.
// +kubebuilder:validation:XValidation:rule="has(self.address) == has(oldSelf.address) && (!has(self.address) || self.address == oldSelf.address)",message="address is immutable"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.replicas) || (has(self.replicas) && self.replicas == oldSelf.replicas)",message="replicas is immutable"
// +kubebuilder:validation:XValidation:rule="!has(self.replicas) || self.replicas == 1 || !has(self.address)",message="a control plane with 3 replicas gets its address from the load balancer plane: leave address empty"
type KubernetesControlPlane struct {
	// Replicas is the count of control plane pods: 1, or 3 for a highly
	// available control plane with etcd. When it is empty, Bedrock sets it
	// from the Setting clusters.default-control-plane-replicas before it
	// makes the control plane. It is immutable, because the storage of the
	// control plane cannot change.
	// +kubebuilder:validation:Enum=1;3
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`
	// A fixed API address in the Subnet. Empty means one is assigned.
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:XValidation:rule="isIP(self) && ip(self).family() == 4",message="address must be an IPv4 address"
	// +optional
	Address string `json:"address,omitempty"`
	// The SecurityGroups of the control plane.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=63
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +listType=set
	SecurityGroups []string `json:"securityGroups"`
}

// The CPU and memory of a worker.
type KubernetesWorkerCompute struct {
	// The number of vCPUs.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=16
	// +kubebuilder:default=2
	// +optional
	Cores int32 `json:"cores,omitempty"`
	// The memory in MiB.
	// +kubebuilder:validation:Minimum=1024
	// +kubebuilder:validation:Maximum=65536
	// +kubebuilder:default=4096
	// +optional
	MemoryMiB int32 `json:"memoryMiB,omitempty"`
}

// The disk of a worker.
type KubernetesWorkerDisk struct {
	// The size in GiB.
	// +kubebuilder:validation:Minimum=20
	// +kubebuilder:validation:Maximum=500
	// +kubebuilder:default=40
	// +optional
	SizeGi int32 `json:"sizeGi,omitempty"`
}

// A worker VM of the cluster.
type KubernetesWorker struct {
	// The name of the worker.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`
	// The CPU and memory.
	// +kubebuilder:default={}
	// +optional
	Compute KubernetesWorkerCompute `json:"compute"`
	// The boot disk.
	// +kubebuilder:default={}
	// +optional
	RootDisk KubernetesWorkerDisk `json:"rootDisk"`
	// The image of the worker.
	Image commonv1.ImageRef `json:"image"`
	// The SecurityGroups of the worker.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=63
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +listType=set
	SecurityGroups []string `json:"securityGroups"`
	// A fixed IP address. Empty means one is assigned.
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:XValidation:rule="isIP(self) && ip(self).family() == 4",message="address must be an IPv4 address"
	// +optional
	Address string `json:"address,omitempty"`
	// The names of the SSHKeys that the worker accepts.
	// +kubebuilder:validation:MaxItems=10
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +optional
	// +listType=set
	SSHKeys []string `json:"sshKeys,omitempty"`
}

// The wanted state of the Kubernetes cluster.
// +kubebuilder:validation:XValidation:rule="!has(self.workers) || !has(oldSelf.workers) || self.workers.all(n, !oldSelf.workers.exists(o, o.name == n.name && (has(o.address) != has(n.address) || (has(n.address) && o.address != n.address))))",message="a worker address is immutable"
type KubernetesClusterSpec struct {
	// The Kubernetes version.
	// +kubebuilder:validation:MaxLength=50
	// +kubebuilder:validation:Pattern=`^v[0-9]+\.[0-9]+\.[0-9]+\+k0s\.[0-9]+$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="version is immutable"
	Version string `json:"version"`
	// The network of the cluster.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="network is immutable"
	// +kubebuilder:default={}
	// +optional
	Network KubernetesClusterNetwork `json:"network"`
	// The control plane.
	ControlPlane KubernetesControlPlane `json:"controlPlane"`
	// The worker VMs.
	// +kubebuilder:validation:MaxItems=50
	// +optional
	// +listType=map
	// +listMapKey=name
	Workers []KubernetesWorker `json:"workers,omitempty"`
	// WorkerSpread places the worker VMs on different hosts, so the loss of
	// one host takes at most one worker. Preferred (the default) spreads
	// them while the hosts have room. Required never puts two workers on one
	// host; use it for a highly available cluster with no more workers than
	// hosts that run VMs.
	// +kubebuilder:validation:Enum=Preferred;Required
	// +kubebuilder:default=Preferred
	// +optional
	WorkerSpread string `json:"workerSpread,omitempty"`
	// Stop the cluster and keep its data.
	// +optional
	Suspended bool `json:"suspended,omitempty"`
}

// The state of the control plane.
type KubernetesControlPlaneStatus struct {
	// Address is the API address of the cluster: the address of the pod
	// with one replica, or the virtual address in the load balancer plane
	// with three replicas.
	// +optional
	Address string `json:"address,omitempty"`
	// PodAddresses are the addresses of the control plane pods on the
	// Subnet when the control plane has three replicas.
	// +kubebuilder:validation:MaxItems=3
	// +listType=atomic
	// +optional
	PodAddresses []string `json:"podAddresses,omitempty"`
	// Whether the control plane serves the API.
	// +optional
	Ready bool `json:"ready,omitempty"`
	// ReadyReplicas counts the ready control plane pods.
	// +optional
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`
}

// The state of a worker.
type KubernetesWorkerStatus struct {
	// The name of the worker.
	Name string `json:"name"`
	// The phase of the worker.
	// +optional
	Phase string `json:"phase,omitempty"`
	// The VirtualMachine of the worker.
	// +optional
	VM string `json:"vm,omitempty"`
}

const (
	// KubernetesCertificateSecret is a certificate in a Secret of k0smotron.
	KubernetesCertificateSecret = "Secret"
	// KubernetesCertificatePod stands for the certificates that k0s signs
	// in a control plane pod when it starts.
	KubernetesCertificatePod = "Pod"

	KubernetesRenewalSecrets      = "RenewSecrets"
	KubernetesRenewalEtcd         = "RollEtcd"
	KubernetesRenewalControlPlane = "RollControlPlane"

	// ConditionCertificatesRenewing is True while Bedrock renews the
	// certificates of the control plane.
	ConditionCertificatesRenewing = "CertificatesRenewing"
)

// KubernetesCertificateStatus is the end date of a certificate of the
// control plane.
type KubernetesCertificateStatus struct {
	// Name is the Secret, or the control plane pod whose k0s signed its
	// certificates when it started.
	Name string `json:"name"`
	// Secret or Pod.
	// +kubebuilder:validation:Enum=Secret;Pod
	Kind string `json:"kind"`
	// NotAfter is the end date. For a pod it is the start of k0s plus the
	// lifetime of the k0s certificates.
	NotAfter metav1.Time `json:"notAfter"`
}

// KubernetesCertificateRenewal is the renewal of the control plane
// certificates that runs.
type KubernetesCertificateRenewal struct {
	// RenewSecrets, RollEtcd or RollControlPlane.
	// +kubebuilder:validation:Enum=RenewSecrets;RollEtcd;RollControlPlane
	Phase string `json:"phase"`
	// StartedAt is the start of the renewal.
	StartedAt metav1.Time `json:"startedAt"`
	// When the current phase began.
	// +optional
	PhaseStartedAt *metav1.Time `json:"phaseStartedAt,omitempty"`
	// Pods are the UIDs of the pods that the phase replaces, as they were
	// when it started.
	// +kubebuilder:validation:MaxItems=3
	// +listType=set
	// +optional
	Pods []string `json:"pods,omitempty"`
	// Details of the renewal.
	// +optional
	Message string `json:"message,omitempty"`
}

// The observed state of the Kubernetes cluster.
type KubernetesClusterStatus struct {
	commonv1.CommonStatus `json:",inline"`
	// Pending, Provisioning, Ready, Suspended, Failed or Deleting.
	// +kubebuilder:validation:Enum=Pending;Provisioning;Ready;Suspended;Failed;Deleting
	// +optional
	Phase string `json:"phase,omitempty"`
	// The state of the control plane.
	// +optional
	ControlPlane KubernetesControlPlaneStatus `json:"controlPlane"`
	// The URL of the Kubernetes API of the cluster.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`
	// The Secret with the kubeconfig of the cluster.
	// +optional
	KubeconfigSecret string `json:"kubeconfigSecret,omitempty"`
	// The state of the workers.
	// +optional
	// +listType=map
	// +listMapKey=name
	Workers []KubernetesWorkerStatus `json:"workers,omitempty"`
	// Certificates are the end dates of the certificates of the control
	// plane that k0smotron does not renew.
	// +optional
	// +listType=map
	// +listMapKey=name
	Certificates []KubernetesCertificateStatus `json:"certificates,omitempty"`
	// CertificateRenewal is the renewal that runs.
	// +optional
	CertificateRenewal *KubernetesCertificateRenewal `json:"certificateRenewal,omitempty"`
	// CertificatesRenewedAt is the end of the last renewal.
	// +optional
	CertificatesRenewedAt *metav1.Time `json:"certificatesRenewedAt,omitempty"`
}

// A managed Kubernetes cluster of a project.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=kc
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 40",message="the name must have at most 40 characters"
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label"
// +kubebuilder:validation:XValidation:rule="!has(self.spec.workers) || self.spec.workers.all(w, self.metadata.name.size() + w.name.size() + 1 <= 52)",message="the cluster name, a dash and a worker name must have at most 52 characters"
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.spec.version`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Endpoint",type=string,JSONPath=`.status.endpoint`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type KubernetesCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              KubernetesClusterSpec   `json:"spec"`
	Status            KubernetesClusterStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type KubernetesClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []KubernetesCluster `json:"items"`
}

func init() {
	SchemeBuilder.Register(&KubernetesCluster{}, &KubernetesClusterList{})
}
