package v1alpha1

import (
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	ContainerPhasePending = "Pending"
	ContainerPhaseRunning = "Running"
	ContainerPhaseStopped = "Stopped"
	ContainerPhaseFailed  = "Failed"

	ContainerStrategyRecreate      = "Recreate"
	ContainerStrategyRollingUpdate = "RollingUpdate"

	ContainerProtocolTCP  = "TCP"
	ContainerProtocolUDP  = "UDP"
	ContainerProtocolSCTP = "SCTP"

	ContainerFieldManager = "bedrock-container"

	AnnotationRestartedAt = "bedrock.cloudyfolks.io/restarted-at"
)

// An environment variable.
// +kubebuilder:validation:XValidation:rule="has(self.value) != has(self.valueFrom)",message="set exactly one of value and valueFrom"
type ContainerEnvVar struct {
	// The name of the variable.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[-._a-zA-Z][-._a-zA-Z0-9]*$`
	Name string `json:"name"`
	// The value. Set it or valueFrom.
	// +kubebuilder:validation:MaxLength=32768
	// +optional
	Value *string `json:"value,omitempty"`
	// Where the value comes from.
	// +optional
	ValueFrom *ContainerEnvSource `json:"valueFrom,omitempty"`
}

// The source of a value.
type ContainerEnvSource struct {
	// A key of a Secret.
	SecretKeyRef *ContainerSecretKeyRef `json:"secretKeyRef"`
}

// A key of a Secret.
type ContainerSecretKeyRef struct {
	// The name of the Secret.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	Name string `json:"name"`
	// The key in the Secret.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[-._a-zA-Z0-9]+$`
	Key string `json:"key"`
}

// A port that the container listens on.
type ContainerPort struct {
	// The name of the port.
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +optional
	Name string `json:"name,omitempty"`
	// The port number.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
	// TCP, UDP or SCTP.
	// +kubebuilder:validation:Enum=TCP;UDP;SCTP
	// +kubebuilder:default=TCP
	// +optional
	Protocol string `json:"protocol,omitempty"`
}

// The CPU and memory of each replica.
// +kubebuilder:validation:XValidation:rule="!has(self.requests) || !has(self.limits) || ((!has(self.requests.cpu) || !has(self.limits.cpu) || quantity(string(self.requests.cpu)).compareTo(quantity(string(self.limits.cpu))) <= 0) && (!has(self.requests.memory) || !has(self.limits.memory) || quantity(string(self.requests.memory)).compareTo(quantity(string(self.limits.memory))) <= 0))",message="requests must not be above limits"
// +kubebuilder:validation:XValidation:rule="!has(self.limits) || !has(self.limits.cpu) || quantity(string(self.limits.cpu)).compareTo(quantity('32')) <= 0",message="limits.cpu must be at most 32"
// +kubebuilder:validation:XValidation:rule="!has(self.limits) || !has(self.limits.memory) || quantity(string(self.limits.memory)).compareTo(quantity('256Gi')) <= 0",message="limits.memory must be at most 256Gi"
type ContainerResources struct {
	// What is reserved.
	// +kubebuilder:default={}
	// +optional
	Requests ContainerRequests `json:"requests"`
	// The most that may be used.
	// +kubebuilder:default={}
	// +optional
	Limits ContainerLimits `json:"limits"`
}

// Reserved CPU and memory.
type ContainerRequests struct {
	// CPU.
	// +kubebuilder:default="100m"
	// +optional
	CPU *resource.Quantity `json:"cpu,omitempty"`
	// Memory.
	// +kubebuilder:default="128Mi"
	// +optional
	Memory *resource.Quantity `json:"memory,omitempty"`
}

// CPU and memory limits.
type ContainerLimits struct {
	// CPU.
	// +kubebuilder:default="500m"
	// +optional
	CPU *resource.Quantity `json:"cpu,omitempty"`
	// Memory.
	// +kubebuilder:default="512Mi"
	// +optional
	Memory *resource.Quantity `json:"memory,omitempty"`
}

// A command in the container.
type ContainerExec struct {
	// The command and its arguments.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=atomic
	Command []string `json:"command"`
}

// A health check.
// +kubebuilder:validation:XValidation:rule="[has(self.exec), has(self.httpGet), has(self.tcpSocket), has(self.grpc)].filter(h, h).size() == 1 && (!has(self.httpGet) || (self.httpGet.port >= 1 && self.httpGet.port <= 65535)) && (!has(self.tcpSocket) || (self.tcpSocket.port >= 1 && self.tcpSocket.port <= 65535)) && (!has(self.grpc) || (self.grpc.port >= 1 && self.grpc.port <= 65535))",message="a probe needs exactly one handler and a valid port for a network handler"
type ContainerProbe struct {
	// Run a command.
	// +optional
	Exec *ContainerExec `json:"exec,omitempty"`
	// Send an HTTP request.
	HTTPGet *ContainerHTTPGet `json:"httpGet,omitempty"`
	// Open a TCP connection.
	TCPSocket *ContainerTCPSocket `json:"tcpSocket,omitempty"`
	// Call the gRPC health service.
	GRPC *ContainerGRPC `json:"grpc,omitempty"`
	// The wait before the first check.
	// +kubebuilder:validation:Minimum=0
	// +optional
	InitialDelaySeconds *int32 `json:"initialDelaySeconds,omitempty"`
	// The time between checks.
	// +kubebuilder:validation:Minimum=1
	// +optional
	PeriodSeconds *int32 `json:"periodSeconds,omitempty"`
	// The time limit of a check.
	// +kubebuilder:validation:Minimum=1
	// +optional
	TimeoutSeconds *int32 `json:"timeoutSeconds,omitempty"`
	// The successes before the check passes again.
	// +kubebuilder:validation:Minimum=1
	// +optional
	SuccessThreshold *int32 `json:"successThreshold,omitempty"`
	// The failures before the check fails.
	// +kubebuilder:validation:Minimum=1
	// +optional
	FailureThreshold *int32 `json:"failureThreshold,omitempty"`
}

// An HTTP check.
type ContainerHTTPGet struct {
	// The path of the request.
	Path string `json:"path,omitempty"`
	// The port of the request.
	Port int32 `json:"port"`
}

// A TCP check.
type ContainerTCPSocket struct {
	// The port to connect to.
	Port int32 `json:"port"`
}

// A gRPC check.
type ContainerGRPC struct {
	// The port of the health service.
	Port int32 `json:"port"`
	// The service name to ask about.
	Service string `json:"service,omitempty"`
}

// The health checks of a container.
type ContainerProbes struct {
	// When it fails, the replica restarts.
	// +optional
	Liveness *ContainerProbe `json:"liveness,omitempty"`
	// While it fails, the replica gets no traffic.
	// +optional
	Readiness *ContainerProbe `json:"readiness,omitempty"`
}

// Automatic scaling of the replicas.
// +kubebuilder:validation:XValidation:rule="self.min <= self.max",message="min must not be above max"
type ContainerAutoscale struct {
	// The fewest replicas.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=20
	Min int32 `json:"min"`
	// The most replicas.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=20
	Max int32 `json:"max"`
	// The CPU use to aim for, in percent of the request.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +optional
	CPUPercent *int32 `json:"cpuPercent,omitempty"`
	// The memory use to aim for, in percent of the request.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +optional
	MemoryPercent *int32 `json:"memoryPercent,omitempty"`
}

// A Volume that the container mounts.
type ContainerVolume struct {
	// The name of the Volume.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	VolumeRef string `json:"volumeRef"`
	// Where it is mounted.
	// +kubebuilder:validation:MaxLength=4096
	// +kubebuilder:validation:Pattern=`^/[^:]+$`
	MountPath string `json:"mountPath"`
}

// The network of a container.
// +kubebuilder:validation:XValidation:rule="has(self.address) == has(oldSelf.address) && (!has(self.address) || self.address == oldSelf.address)",message="address is immutable"
// +kubebuilder:validation:XValidation:rule="!(has(self.address) && has(self.addresses))",message="set address or addresses, not both"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.addresses) || (has(self.addresses) && oldSelf.addresses.all(a, a in self.addresses))",message="addresses entries are immutable"
type ContainerNetwork struct {
	// The Subnet of the replicas.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="subnetRef is immutable"
	// +kubebuilder:default=default
	// +optional
	SubnetRef string `json:"subnetRef,omitempty"`
	// A fixed IP address for one replica.
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:XValidation:rule="isIP(self) && ip(self).family() == 4",message="address must be an IPv4 address"
	// +optional
	Address string `json:"address,omitempty"`
	// Fixed IP addresses for the replicas.
	// +kubebuilder:validation:MaxItems=20
	// +kubebuilder:validation:items:MaxLength=15
	// +kubebuilder:validation:items:XValidation:rule="isIP(self) && ip(self).family() == 4",message="addresses must be IPv4 addresses"
	// +optional
	// +listType=set
	Addresses []string `json:"addresses,omitempty"`
	// The SecurityGroups of the replicas.
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=63
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +optional
	// +listType=set
	SecurityGroups []string `json:"securityGroups,omitempty"`
}

// The wanted state of the container.
// +kubebuilder:validation:XValidation:rule="!has(self.replicas) || !has(self.autoscale)",message="replicas and autoscale exclude each other"
// +kubebuilder:validation:XValidation:rule="!has(self.network.address) || (!has(self.autoscale) && (!has(self.replicas) || self.replicas <= 1))",message="address needs replicas of at most 1 and no autoscale"
// +kubebuilder:validation:XValidation:rule="!has(self.network.addresses) || (!has(self.autoscale) && (has(self.replicas) ? self.replicas : 1) <= self.network.addresses.size())",message="addresses need replicas of at most the number of addresses and no autoscale"
// +kubebuilder:validation:XValidation:rule="!has(self.volumes) || self.volumes.size() == 0 || (!has(self.autoscale) && (!has(self.replicas) || self.replicas <= 1))",message="volumes need replicas of at most 1 and no autoscale"
// +kubebuilder:validation:XValidation:rule="!has(self.strategy) || self.strategy == 'Recreate' || (!has(self.network.address) && !has(self.network.addresses) && (!has(self.volumes) || self.volumes.size() == 0))",message="address, addresses and volumes need the strategy Recreate"
type ContainerSpec struct {
	// The container image.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	Image string `json:"image"`
	// Replaces the entrypoint of the image.
	// +kubebuilder:validation:MaxItems=64
	// +optional
	// +listType=atomic
	Command []string `json:"command,omitempty"`
	// The arguments of the command.
	// +kubebuilder:validation:MaxItems=256
	// +optional
	// +listType=atomic
	Args []string `json:"args,omitempty"`
	// Environment variables.
	// +kubebuilder:validation:MaxItems=128
	// +optional
	// +listType=map
	// +listMapKey=name
	Env []ContainerEnvVar `json:"env,omitempty"`
	// The ports that the container listens on.
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:XValidation:rule="self.all(a, self.exists_one(b, b.port == a.port && (has(a.protocol) ? a.protocol : 'TCP') == (has(b.protocol) ? b.protocol : 'TCP')))",message="a port and protocol can be listed once"
	// +optional
	// +listType=atomic
	Ports []ContainerPort `json:"ports,omitempty"`
	// CPU and memory of each replica.
	// +kubebuilder:default={}
	// +optional
	Resources ContainerResources `json:"resources"`
	// The number of replicas. 0 stops the container.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=20
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`
	// How a change is rolled out: Recreate or RollingUpdate.
	// +kubebuilder:validation:Enum=Recreate;RollingUpdate
	// +optional
	Strategy string `json:"strategy,omitempty"`
	// The group ID that owns the mounted volumes.
	// +kubebuilder:validation:Minimum=0
	// +optional
	FSGroup *int64 `json:"fsGroup,omitempty"`
	// Health checks.
	// +optional
	Probes *ContainerProbes `json:"probes,omitempty"`
	// Automatic scaling, instead of replicas.
	// +optional
	Autoscale *ContainerAutoscale `json:"autoscale,omitempty"`
	// Volumes to mount.
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:XValidation:rule="self.all(a, self.exists_one(b, b.volumeRef == a.volumeRef))",message="a volume can be listed once"
	// +kubebuilder:validation:XValidation:rule="self.all(a, self.exists_one(b, b.mountPath == a.mountPath))",message="a mount path can be used once"
	// +optional
	// +listType=atomic
	Volumes []ContainerVolume `json:"volumes,omitempty"`
	// Secrets with registry credentials.
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +optional
	// +listType=set
	ImagePullSecrets []string `json:"imagePullSecrets,omitempty"`
	// The Subnet, addresses and SecurityGroups.
	// +kubebuilder:default={}
	// +optional
	Network ContainerNetwork `json:"network"`
}

// The state of a replica.
type ContainerPodStatus struct {
	// The name of the pod.
	Name string `json:"name"`
	// The phase of the pod.
	Phase string `json:"phase,omitempty"`
	// Whether the replica is ready.
	Ready bool `json:"ready"`
	// The host that runs the replica.
	Node string `json:"node,omitempty"`
	// When the replica started.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
}

// The observed state of the container.
type ContainerStatus struct {
	commonv1.CommonStatus `json:",inline"`
	// Pending, Running, Stopped or Failed.
	// +kubebuilder:validation:Enum=Pending;Running;Stopped;Failed
	// +optional
	Phase string `json:"phase,omitempty"`
	// The number of replicas.
	// +optional
	Replicas int32 `json:"replicas,omitempty"`
	// The number of ready replicas.
	// +optional
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`
	// The IP addresses of the replicas.
	// +optional
	// +listType=atomic
	Addresses []string `json:"addresses,omitempty"`
	// The Deployment that runs the replicas.
	// +optional
	Deployment string `json:"deployment,omitempty"`
	// The replicas.
	// +kubebuilder:validation:MaxItems=50
	// +optional
	// +listType=atomic
	Pods []ContainerPodStatus `json:"pods,omitempty"`
}

// A container app of a project.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=ctr
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 52",message="the name must have at most 52 characters"
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label"
// +kubebuilder:printcolumn:name="Image",type=string,JSONPath=`.spec.image`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Replicas",type=integer,JSONPath=`.status.replicas`
// +kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.readyReplicas`
// +kubebuilder:printcolumn:name="Address",type=string,JSONPath=`.status.addresses[0]`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Container struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ContainerSpec   `json:"spec"`
	Status            ContainerStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ContainerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Container `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Container{}, &ContainerList{})
}
