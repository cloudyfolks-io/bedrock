package v1alpha1

import (
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	ElasticIPTargetVirtualMachine  = "VirtualMachine"
	ElasticIPTargetLoadBalancer    = "LoadBalancer"
	ElasticIPTargetInternetGateway = "InternetGateway"

	LoadBalancerProtocolTCP = "TCP"
	LoadBalancerProtocolUDP = "UDP"

	SecurityGroupProtocolAll  = "all"
	SecurityGroupProtocolICMP = "icmp"
	SecurityGroupProtocolTCP  = "tcp"
	SecurityGroupProtocolUDP  = "udp"
)

// The wanted state of the subnet.
// +kubebuilder:validation:XValidation:rule="isCIDR(self.cidr) && cidr(self.cidr).ip().family() == 4 && string(cidr(self.cidr).masked()) == self.cidr && cidr(self.cidr).prefixLength() >= 16 && cidr(self.cidr).prefixLength() <= 28",message="cidr must be an IPv4 network address with a prefix from 16 to 28"
// +kubebuilder:validation:XValidation:rule="!has(self.gateway) || size(self.gateway) == 0 || (isIP(self.gateway) && cidr(self.cidr).containsIP(self.gateway))",message="gateway must be an address inside cidr"
type SubnetSpec struct {
	// The Network of the subnet.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="networkRef is immutable"
	NetworkRef string `json:"networkRef"`
	// The IPv4 range of the subnet.
	// +kubebuilder:validation:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="isCIDR(self)",message="cidr must be a CIDR"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="cidr is immutable"
	CIDR string `json:"cidr"`
	// The gateway address. Empty means one is assigned.
	// +kubebuilder:validation:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="isIP(self)",message="gateway must be an IP address"
	// +optional
	Gateway string `json:"gateway,omitempty"`
	// Whether the subnet gives addresses by DHCP.
	// +kubebuilder:default=true
	// +optional
	DHCP bool `json:"dhcp"`
	// Addresses that are never assigned.
	// +optional
	// +listType=set
	ExcludeIPs []string `json:"excludeIPs,omitempty"`
	// The DNSZone that the subnet resolves.
	// +optional
	DNSZoneRef string `json:"dnsZoneRef,omitempty"`
	// The MTU of the interfaces in the subnet.
	// +kubebuilder:validation:Minimum=576
	// +kubebuilder:validation:Maximum=9000
	// +optional
	MTU *int32 `json:"mtu,omitempty"`
	// The DNS servers that the subnet gives to its machines.
	// +kubebuilder:validation:MaxItems=4
	// +kubebuilder:validation:items:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="self.all(s, isIP(s) && ip(s).family() == 4)",message="dnsServers must be IPv4 addresses"
	// +optional
	DNSServers []string `json:"dnsServers,omitempty"`
}

// The observed state of the subnet.
type SubnetStatus struct {
	commonv1.CommonStatus `json:",inline"`
}

// An IPv4 subnet in a Network.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=snet
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Network",type=string,JSONPath=`.spec.networkRef`
// +kubebuilder:printcolumn:name="CIDR",type=string,JSONPath=`.spec.cidr`
// +kubebuilder:printcolumn:name="Gateway",type=string,JSONPath=`.spec.gateway`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label"
type Subnet struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              SubnetSpec   `json:"spec"`
	Status            SubnetStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type SubnetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Subnet `json:"items"`
}

// What a public address leads to.
// +kubebuilder:validation:XValidation:rule="!has(self.subnetRef) || self.kind == 'VirtualMachine'",message="subnetRef selects a VirtualMachine interface"
type ElasticIPTarget struct {
	// VirtualMachine, LoadBalancer or InternetGateway.
	// +kubebuilder:validation:Enum=VirtualMachine;LoadBalancer;InternetGateway
	Kind string `json:"kind"`
	// The name of the object.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// The Subnet of the interface to use, for a VM with several.
	// +optional
	SubnetRef string `json:"subnetRef,omitempty"`
}

// The wanted state of the public address.
// +kubebuilder:validation:XValidation:rule="has(self.providerNetwork) == has(oldSelf.providerNetwork) && (!has(self.providerNetwork) || self.providerNetwork == oldSelf.providerNetwork)",message="providerNetwork is immutable"
// +kubebuilder:validation:XValidation:rule="!has(self.address) || has(self.providerNetwork)",message="address needs providerNetwork"
// +kubebuilder:validation:XValidation:rule="has(self.address) == has(oldSelf.address) && (!has(self.address) || self.address == oldSelf.address)",message="address is immutable"
type ElasticIPSpec struct {
	// The provider network to take the address from.
	// +kubebuilder:validation:MinLength=1
	// +optional
	ProviderNetwork string `json:"providerNetwork,omitempty"`
	// A specific public address to ask for.
	// +kubebuilder:validation:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="isIP(self)",message="address must be an IP address"
	// +optional
	Address string `json:"address,omitempty"`
	// What the address leads to.
	// +optional
	Target *ElasticIPTarget `json:"target,omitempty"`
}

// The observed state of the public address.
type ElasticIPStatus struct {
	commonv1.CommonStatus `json:",inline"`
	// The public address.
	// +optional
	Address string `json:"address,omitempty"`
	// The provider network of the address.
	// +optional
	ProviderNetwork string `json:"providerNetwork,omitempty"`
}

// A public IPv4 address of a project.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=eip
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Address",type=string,JSONPath=`.status.address`
// +kubebuilder:printcolumn:name="Target",type=string,JSONPath=`.spec.target.name`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type ElasticIP struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ElasticIPSpec   `json:"spec"`
	Status            ElasticIPStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ElasticIPList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ElasticIP `json:"items"`
}

// A backend of a listener.
// +kubebuilder:validation:XValidation:rule="has(self.vmRef) != has(self.containerRef)",message="set exactly one of vmRef and containerRef"
type LoadBalancerTarget struct {
	// The VM that receives the traffic.
	// +kubebuilder:validation:MinLength=1
	// +optional
	VMRef string `json:"vmRef,omitempty"`
	// The Container that receives the traffic.
	// +kubebuilder:validation:MinLength=1
	// +optional
	ContainerRef string `json:"containerRef,omitempty"`
	// The port on the backend.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
}

// LoadBalancerHealthCheck turns the Fabric health check of a listener on or
// off. Fabric probes each endpoint every 5 seconds and takes it out of
// rotation after 3 failures; the timing fields are not used yet.
type LoadBalancerHealthCheck struct {
	// Enabled false turns the check off. A healthCheck without enabled is on.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
	// The time between probes. Not used yet.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=5
	// +optional
	IntervalSeconds int32 `json:"intervalSeconds,omitempty"`
	// The time limit of a probe. Not used yet.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=3
	// +optional
	TimeoutSeconds int32 `json:"timeoutSeconds,omitempty"`
	// The successful probes before a backend is used again. Not used yet.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=3
	// +optional
	SuccessThreshold int32 `json:"successThreshold,omitempty"`
	// The failed probes before a backend is taken out. Not used yet.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=3
	// +optional
	FailureThreshold int32 `json:"failureThreshold,omitempty"`
}

// A port that the load balancer serves.
type LoadBalancerListener struct {
	// The port of the listener.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
	// TCP or UDP.
	// +kubebuilder:validation:Enum=TCP;UDP
	// +kubebuilder:default=TCP
	Protocol string `json:"protocol"`
	// The backends of the listener.
	// +optional
	// +listType=atomic
	Targets []LoadBalancerTarget `json:"targets,omitempty"`
	// HealthCheck turns the Fabric health check of the listener on, or off
	// with enabled false. When it is omitted, a TCP listener is checked if
	// the Setting network.load-balancer.default-health-check is true (bedrock
	// init sets it on a new cluster; an older cluster keeps false), and a UDP
	// listener is not checked.
	// +optional
	HealthCheck *LoadBalancerHealthCheck `json:"healthCheck,omitempty"`
}

// The wanted state of the load balancer.
type LoadBalancerSpec struct {
	// The ElasticIP that makes the load balancer public.
	// +optional
	ElasticIPRef string `json:"elasticIPRef,omitempty"`
	// The ports that the load balancer serves.
	// +kubebuilder:validation:MinItems=1
	// +listType=map
	// +listMapKey=port
	// +listMapKey=protocol
	Listeners []LoadBalancerListener `json:"listeners"`
}

// The observed state of the load balancer.
type LoadBalancerStatus struct {
	commonv1.CommonStatus `json:",inline"`
	// The public address.
	// +optional
	Address string `json:"address,omitempty"`
	// The address inside the network.
	// +optional
	InternalAddress string `json:"internalAddress,omitempty"`
}

// A layer 4 load balancer of a project.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=lb
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Elastic IP",type=string,JSONPath=`.spec.elasticIPRef`
// +kubebuilder:printcolumn:name="Address",type=string,JSONPath=`.status.address`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type LoadBalancer struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              LoadBalancerSpec   `json:"spec"`
	Status            LoadBalancerStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type LoadBalancerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []LoadBalancer `json:"items"`
}

// The wanted state of the internet gateway.
type InternetGatewaySpec struct {
	// The Network that reaches the internet through the gateway.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="networkRef is immutable"
	NetworkRef string `json:"networkRef"`
	// The ElasticIP that the traffic leaves with.
	// +kubebuilder:validation:MinLength=1
	ElasticIPRef string `json:"elasticIPRef"`
	// The Subnet that the gateway serves.
	// +kubebuilder:validation:MinLength=1
	// +optional
	SubnetRef string `json:"subnetRef,omitempty"`
}

// The observed state of the internet gateway.
type InternetGatewayStatus struct {
	commonv1.CommonStatus `json:",inline"`
}

// The way out of a Network to the internet with a public address of its own.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=igw
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Network",type=string,JSONPath=`.spec.networkRef`
// +kubebuilder:printcolumn:name="Elastic IP",type=string,JSONPath=`.spec.elasticIPRef`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type InternetGateway struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              InternetGatewaySpec   `json:"spec"`
	Status            InternetGatewayStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type InternetGatewayList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []InternetGateway `json:"items"`
}

// The addresses of a name.
type DNSRecord struct {
	// The name in the zone.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// The addresses of the name.
	// +kubebuilder:validation:MinItems=1
	// +listType=set
	IPs []string `json:"ips"`
}

// The wanted state of the DNS zone.
type DNSZoneSpec struct {
	// The domain of the zone.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Zone string `json:"zone"`
	// The records of the zone.
	// +optional
	// +listType=map
	// +listMapKey=name
	Records []DNSRecord `json:"records,omitempty"`
}

// The observed state of the DNS zone.
type DNSZoneStatus struct {
	commonv1.CommonStatus `json:",inline"`
}

// A private DNS zone of a project.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=zone
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Zone",type=string,JSONPath=`.spec.zone`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type DNSZone struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DNSZoneSpec   `json:"spec"`
	Status            DNSZoneStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type DNSZoneList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DNSZone `json:"items"`
}

// A rule that allows traffic.
// +kubebuilder:validation:XValidation:rule="has(self.cidr) != has(self.securityGroupRef)",message="exactly one of cidr and securityGroupRef must be set"
// +kubebuilder:validation:XValidation:rule="!has(self.port) || self.protocol in ['tcp', 'udp']",message="port requires the tcp or udp protocol"
// +kubebuilder:validation:XValidation:rule="!has(self.endPort) || (has(self.port) && self.endPort >= self.port)",message="endPort requires port and must not be lower than port"
type SecurityGroupRule struct {
	// all, icmp, tcp or udp.
	// +kubebuilder:validation:Enum=all;icmp;tcp;udp
	// +kubebuilder:default=all
	// +optional
	Protocol string `json:"protocol,omitempty"`
	// The port, or the first port of a range.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port int32 `json:"port,omitempty"`
	// The last port of a range.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	EndPort int32 `json:"endPort,omitempty"`
	// The address range of the other side.
	// +kubebuilder:validation:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="isCIDR(self)",message="cidr must be a CIDR"
	// +optional
	CIDR string `json:"cidr,omitempty"`
	// The SecurityGroup of the other side.
	// +kubebuilder:validation:MinLength=1
	// +optional
	SecurityGroupRef string `json:"securityGroupRef,omitempty"`
}

// The wanted state of the security group.
type SecurityGroupSpec struct {
	// The rules for incoming traffic.
	// +kubebuilder:validation:MaxItems=100
	// +optional
	// +listType=atomic
	Ingress []SecurityGroupRule `json:"ingress,omitempty"`
	// The rules for outgoing traffic.
	// +kubebuilder:validation:MaxItems=100
	// +optional
	// +listType=atomic
	Egress []SecurityGroupRule `json:"egress,omitempty"`
}

// The observed state of the security group.
type SecurityGroupStatus struct {
	commonv1.CommonStatus `json:",inline"`
}

// A set of firewall rules for network interfaces.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=secgroup
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label"
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type SecurityGroup struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              SecurityGroupSpec   `json:"spec"`
	Status            SecurityGroupStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type SecurityGroupList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SecurityGroup `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Subnet{}, &SubnetList{}, &ElasticIP{}, &ElasticIPList{}, &LoadBalancer{}, &LoadBalancerList{}, &InternetGateway{}, &InternetGatewayList{}, &DNSZone{}, &DNSZoneList{}, &SecurityGroup{}, &SecurityGroupList{})
}
