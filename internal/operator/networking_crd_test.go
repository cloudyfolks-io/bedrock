package operator

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
)

func TestSubnetValidation(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()

	subnet := &networkv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "default"},
		Spec:       networkv1.SubnetSpec{NetworkRef: "acme", CIDR: "10.100.1.0/24", Gateway: "10.100.1.1", DHCP: true, ExcludeIPs: []string{"10.100.1.2..10.100.1.10"}},
	}
	createValid(t, c, subnet)
	if err := c.Status().Update(ctx, subnet); err != nil {
		t.Fatalf("status must be writable through the status subresource: %v", err)
	}

	withoutDHCP := &networkv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "static", Namespace: "default"}, Spec: networkv1.SubnetSpec{NetworkRef: "acme", CIDR: "10.100.2.0/24"}}
	createValid(t, c, withoutDHCP)
	var fresh networkv1.Subnet
	if err := c.Get(ctx, client.ObjectKeyFromObject(withoutDHCP), &fresh); err != nil {
		t.Fatal(err)
	}
	if fresh.Spec.DHCP {
		t.Fatal("dhcp false must persist")
	}

	subnet.Spec.CIDR = "10.100.9.0/24"
	updateInvalid(t, c, subnet, "cidr is immutable")
	if err := c.Get(ctx, client.ObjectKeyFromObject(subnet), subnet); err != nil {
		t.Fatal(err)
	}
	subnet.Spec.NetworkRef = "other"
	updateInvalid(t, c, subnet, "networkRef is immutable")

	createInvalid(t, c, &networkv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "bad-cidr", Namespace: "default"}, Spec: networkv1.SubnetSpec{NetworkRef: "acme", CIDR: "10.100.1.0"}}, "cidr must be a CIDR")
	createInvalid(t, c, &networkv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "bad-gateway", Namespace: "default"}, Spec: networkv1.SubnetSpec{NetworkRef: "acme", CIDR: "10.100.3.0/24", Gateway: "gw"}}, "gateway must be an IP address")
}

func TestElasticIPAndLoadBalancerValidation(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()

	reserved := &networkv1.ElasticIP{ObjectMeta: metav1.ObjectMeta{Name: "reserved", Namespace: "default"}, Spec: networkv1.ElasticIPSpec{ProviderNetwork: "public"}}
	createValid(t, c, reserved)
	reserved.Status.Address = "203.0.113.10"
	if err := c.Status().Update(ctx, reserved); err != nil {
		t.Fatalf("status must be writable through the status subresource: %v", err)
	}

	attached := &networkv1.ElasticIP{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec:       networkv1.ElasticIPSpec{ProviderNetwork: "public", Address: "203.0.113.11", Target: &networkv1.ElasticIPTarget{Kind: networkv1.ElasticIPTargetVirtualMachine, Name: "web", SubnetRef: "default"}},
	}
	createValid(t, c, attached)

	badKind := &networkv1.ElasticIP{ObjectMeta: metav1.ObjectMeta{Name: "bad-kind", Namespace: "default"}, Spec: networkv1.ElasticIPSpec{ProviderNetwork: "public", Target: &networkv1.ElasticIPTarget{Kind: "Pod", Name: "x"}}}
	createInvalid(t, c, badKind, "Unsupported value")
	badSubnetRef := &networkv1.ElasticIP{ObjectMeta: metav1.ObjectMeta{Name: "bad-subnet-ref", Namespace: "default"}, Spec: networkv1.ElasticIPSpec{ProviderNetwork: "public", Target: &networkv1.ElasticIPTarget{Kind: networkv1.ElasticIPTargetLoadBalancer, Name: "lb", SubnetRef: "default"}}}
	createInvalid(t, c, badSubnetRef, "subnetRef selects a VirtualMachine interface")
	badAddress := &networkv1.ElasticIP{ObjectMeta: metav1.ObjectMeta{Name: "bad-address", Namespace: "default"}, Spec: networkv1.ElasticIPSpec{ProviderNetwork: "public", Address: "nope"}}
	createInvalid(t, c, badAddress, "address must be an IP address")

	balancer := &networkv1.LoadBalancer{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: networkv1.LoadBalancerSpec{
			ElasticIPRef: "web",
			Listeners: []networkv1.LoadBalancerListener{{
				Port: 443, Protocol: networkv1.LoadBalancerProtocolTCP,
				Targets:     []networkv1.LoadBalancerTarget{{VMRef: "web", Port: 8443}},
				HealthCheck: &networkv1.LoadBalancerHealthCheck{},
			}},
		},
	}
	createValid(t, c, balancer)
	if balancer.Spec.Listeners[0].HealthCheck.IntervalSeconds != 5 {
		t.Fatalf("health check defaults missing: %+v", balancer.Spec.Listeners[0].HealthCheck)
	}

	badProtocol := &networkv1.LoadBalancer{ObjectMeta: metav1.ObjectMeta{Name: "bad-protocol", Namespace: "default"}, Spec: networkv1.LoadBalancerSpec{Listeners: []networkv1.LoadBalancerListener{{Port: 53, Protocol: "SCTP"}}}}
	createInvalid(t, c, badProtocol, "Unsupported value")
	badPort := &networkv1.LoadBalancer{ObjectMeta: metav1.ObjectMeta{Name: "bad-port", Namespace: "default"}, Spec: networkv1.LoadBalancerSpec{Listeners: []networkv1.LoadBalancerListener{{Port: 70000, Protocol: "TCP"}}}}
	createInvalid(t, c, badPort, "spec.listeners[0].port")
	createInvalid(t, c, &networkv1.LoadBalancer{ObjectMeta: metav1.ObjectMeta{Name: "no-listeners", Namespace: "default"}}, "spec.listeners")
}

func TestInternetGatewayValidation(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()

	viaGateway := &networkv1.ElasticIP{
		ObjectMeta: metav1.ObjectMeta{Name: "egress", Namespace: "default"},
		Spec:       networkv1.ElasticIPSpec{ProviderNetwork: "public", Target: &networkv1.ElasticIPTarget{Kind: networkv1.ElasticIPTargetInternetGateway, Name: "gw"}},
	}
	createValid(t, c, viaGateway)
	badSubnetRef := &networkv1.ElasticIP{ObjectMeta: metav1.ObjectMeta{Name: "bad-subnet-ref", Namespace: "default"}, Spec: networkv1.ElasticIPSpec{ProviderNetwork: "public", Target: &networkv1.ElasticIPTarget{Kind: networkv1.ElasticIPTargetInternetGateway, Name: "gw", SubnetRef: "default"}}}
	createInvalid(t, c, badSubnetRef, "subnetRef selects a VirtualMachine interface")

	gateway := &networkv1.InternetGateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"},
		Spec:       networkv1.InternetGatewaySpec{NetworkRef: "acme", ElasticIPRef: "egress"},
	}
	createValid(t, c, gateway)
	if err := c.Status().Update(ctx, gateway); err != nil {
		t.Fatalf("status must be writable through the status subresource: %v", err)
	}
	withSubnet := &networkv1.InternetGateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw-subnet", Namespace: "default"},
		Spec:       networkv1.InternetGatewaySpec{NetworkRef: "acme", ElasticIPRef: "egress", SubnetRef: "default"},
	}
	createValid(t, c, withSubnet)

	createInvalid(t, c, &networkv1.InternetGateway{ObjectMeta: metav1.ObjectMeta{Name: "no-eip", Namespace: "default"}, Spec: networkv1.InternetGatewaySpec{NetworkRef: "acme"}}, "spec.elasticIPRef")
	createInvalid(t, c, &networkv1.InternetGateway{ObjectMeta: metav1.ObjectMeta{Name: "no-network", Namespace: "default"}, Spec: networkv1.InternetGatewaySpec{ElasticIPRef: "egress"}}, "spec.networkRef")

	if err := c.Get(ctx, client.ObjectKeyFromObject(gateway), gateway); err != nil {
		t.Fatal(err)
	}
	gateway.Spec.NetworkRef = "other"
	updateInvalid(t, c, gateway, "networkRef is immutable")
}

func TestDNSZoneAndSecurityGroupValidation(t *testing.T) {
	c, _ := StartTestEnv(t)

	zone := &networkv1.DNSZone{
		ObjectMeta: metav1.ObjectMeta{Name: "internal", Namespace: "default"},
		Spec:       networkv1.DNSZoneSpec{Zone: "internal.example.test", Records: []networkv1.DNSRecord{{Name: "db", IPs: []string{"10.100.1.5"}}}},
	}
	createValid(t, c, zone)
	createInvalid(t, c, &networkv1.DNSZone{ObjectMeta: metav1.ObjectMeta{Name: "bad-zone", Namespace: "default"}, Spec: networkv1.DNSZoneSpec{Zone: "Not A Zone"}}, "spec.zone")
	createInvalid(t, c, &networkv1.DNSZone{ObjectMeta: metav1.ObjectMeta{Name: "bad-record", Namespace: "default"}, Spec: networkv1.DNSZoneSpec{Zone: "x.test", Records: []networkv1.DNSRecord{{Name: "db"}}}}, "spec.records[0].ips")

	group := &networkv1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: networkv1.SecurityGroupSpec{
			Ingress: []networkv1.SecurityGroupRule{
				{Protocol: networkv1.SecurityGroupProtocolTCP, Port: 8000, EndPort: 8100, CIDR: "0.0.0.0/0"},
				{SecurityGroupRef: "db"},
			},
			Egress: []networkv1.SecurityGroupRule{{CIDR: "0.0.0.0/0"}},
		},
	}
	createValid(t, c, group)

	invalid := map[string]networkv1.SecurityGroupRule{
		"exactly one of cidr and securityGroupRef must be set":  {Protocol: "tcp", Port: 80},
		"port requires the tcp or udp protocol":                 {Protocol: "icmp", Port: 80, CIDR: "10.0.0.0/8"},
		"endPort requires port and must not be lower than port": {Protocol: "tcp", Port: 90, EndPort: 80, CIDR: "10.0.0.0/8"},
		"cidr must be a CIDR":                                   {CIDR: "10.0.0.0"},
		"Unsupported value":                                     {Protocol: "sctp", CIDR: "10.0.0.0/8"},
	}
	for message, rule := range invalid {
		bad := &networkv1.SecurityGroup{ObjectMeta: metav1.ObjectMeta{GenerateName: "bad-", Namespace: "default"}, Spec: networkv1.SecurityGroupSpec{Ingress: []networkv1.SecurityGroupRule{rule}}}
		createInvalid(t, c, bad, message)
	}
}
