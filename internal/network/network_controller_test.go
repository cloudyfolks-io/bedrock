package network

import (
	"context"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabrictest"
)

func reconcileNetwork(t *testing.T, c client.Client, name string) reconcile.Result {
	t.Helper()
	result, err := (&NetworkReconciler{Client: c}).Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func getNetwork(t *testing.T, c client.Client, name string) networkv1.Network {
	t.Helper()
	var network networkv1.Network
	if err := c.Get(context.Background(), client.ObjectKey{Name: name}, &network); err != nil {
		t.Fatal(err)
	}
	return network
}

func requireCondition(t *testing.T, conditions []metav1.Condition, conditionType string, status metav1.ConditionStatus, reason string) {
	t.Helper()
	got := meta.FindStatusCondition(conditions, conditionType)
	if got == nil || got.Status != status || got.Reason != reason {
		t.Fatalf("condition %s: want %s/%s, got %+v", conditionType, status, reason, got)
	}
}

func createNetwork(t *testing.T, c client.Client) networkv1.Network {
	t.Helper()
	network := networkOf(unique(t, "net"), "acme", "10.100.0.0/16")
	requireAccepted(t, c, network)
	return *network
}

func createExternalNetwork(t *testing.T, c client.Client) networkv1.Network {
	t.Helper()
	network := networkOf(unique(t, "net"), "acme", "10.100.0.0/16")
	network.Spec.EnableExternal = true
	requireAccepted(t, c, network)
	return *network
}

func publicSettings(t *testing.T) {
	t.Helper()
	setSetting(t, "network.provider-networks", publicNetworks)
}

func bgpSettings(t *testing.T) {
	t.Helper()
	for key, value := range bgpValues(nil) {
		setSetting(t, key, value)
	}
}

func networkWithoutEgressRouter(t *testing.T) externalFixture {
	t.Helper()
	c := cleanEnv(t)
	bgpSettings(t)
	for key, value := range networkEgressValues() {
		setSetting(t, key, value)
	}
	network := createExternalNetwork(t, c)
	if network.Spec.InternetAccess != "Shared" {
		t.Fatalf("default internetAccess %q", network.Spec.InternetAccess)
	}
	reconcileNetwork(t, c, network.Name)
	if err := fabrictest.MarkVpcStandby(context.Background(), c, network.Name); err != nil {
		t.Fatal(err)
	}
	ns := newNamespace(t, network.Spec.TenantRef, unique(t, "p"))
	requireAccepted(t, c, policySubnet(ns, "default", network.Name, "10.100.1.0/24"))
	return externalFixture{c: c, tenant: network.Spec.TenantRef, network: network, namespace: ns}
}

func egressRouterVpc() *unstructured.Unstructured {
	return fabric.Vpc(underlayMeta("Vpc", EgressVpcName), fabric.VpcSpec{})
}

func markEgressRouterStandby(t *testing.T, c client.Client) {
	t.Helper()
	if err := fabrictest.MarkVpcStandby(context.Background(), c, EgressVpcName); err != nil {
		t.Fatal(err)
	}
}

func readyEgressDependencies(t *testing.T, c client.Client, cfg Config) {
	t.Helper()
	ctx := context.Background()
	if err := fabrictest.SetVpcSubnets(ctx, c, EgressVpcName, EgressManagedSubnetName); err != nil {
		t.Fatal(err)
	}
	transit := ExternalSubnetName(cfg.BGP.Transit)
	name := ServicesPortName(EgressVpcName, transit)
	requireAccepted(t, c, fabric.OvnEipLRP(fabric.Meta{Name: name}, transit))
	if err := fabrictest.MarkEipAllocated(ctx, c, name, "100.65.0.2"); err != nil {
		t.Fatal(err)
	}
	for _, obj := range EgressObjects(cfg) {
		switch obj.GroupVersionKind() {
		case fabric.OvnEipGVK:
			if specText(obj, "type") != "lrp" {
				continue
			}
			requireAccepted(t, c, obj)
			if err := fabrictest.MarkEipAllocated(ctx, c, obj.GetName(), cfg.Egress.RouterAddress.String()); err != nil {
				t.Fatal(err)
			}
		case fabric.OvnSnatRuleGVK:
			requireAccepted(t, c, obj)
			if err := fabrictest.MarkSnatRuleReady(ctx, c, obj.GetName()); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func sharedNetworkFixture(t *testing.T) externalFixture {
	t.Helper()
	f := networkWithoutEgressRouter(t)
	requireAccepted(t, f.c, egressRouterVpc())
	markEgressRouterStandby(t, f.c)
	readyEgressDependencies(t, f.c, sharedVpcInput(t).Config)
	return f
}

func requireNetworkEgress(t *testing.T, f externalFixture, mode string, allows ...any) {
	t.Helper()
	reconcileNetwork(t, f.c, f.network.Name)
	status := getNetwork(t, f.c, f.network.Name).Status
	requireCondition(t, status.Conditions, commonv1.ConditionReady, metav1.ConditionTrue, ReasonVpcReady)
	address := ""
	var want []any
	if mode == "Shared" {
		address = "91.246.31.9"
		want = append(want, allows...)
		want = append(want, map[string]any{
			"priority": int64(20000), "action": "reroute", "nextHopIP": "100.66.0.2",
			"match": `outport == "` + f.network.Name + `-provider-transit" && ip4.src == {10.100.0.0/16} && ip4.dst != {10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10}`,
		})
	}
	if status.Egress != mode || status.EgressAddress != address || status.ServicesIdentity != "100.67.0.1" {
		t.Fatalf("want %s with address %q, got %+v", mode, address, status)
	}
	vpc := vpcOf(t, f.c, f.network.Name)
	if len(want) == 0 {
		requireVpcFieldEmpty(t, f.c, vpc.GetName(), "policyRoutes")
	} else if got := specOf(vpc, "policyRoutes"); !reflect.DeepEqual(got, want) {
		t.Fatalf("policies %v, want %v", got, want)
	}
	if got := specOf(vpc, "staticRoutes"); !reflect.DeepEqual(got, []any{map[string]any{"policy": "policyDst", "cidr": "0.0.0.0/0", "nextHopIP": "100.65.0.1"}}) {
		t.Fatalf("static routes %v", got)
	}
}

func TestNetworkSharedEgressWaitsForRouter(t *testing.T) {
	f := networkWithoutEgressRouter(t)
	requireNetworkEgress(t, f, "None")
	requireAccepted(t, f.c, egressRouterVpc())
	requireNetworkEgress(t, f, "None")
	markEgressRouterStandby(t, f.c)
	requireNetworkEgress(t, f, "None")
	readyEgressDependencies(t, f.c, sharedVpcInput(t).Config)
	requireNetworkEgress(t, f, "Shared")
	router := vpcOf(t, f.c, EgressVpcName)
	router.SetLabels(map[string]string{LabelManaged: "true"})
	if err := f.c.Update(context.Background(), router); err != nil {
		t.Fatal(err)
	}
	requireNetworkEgress(t, f, "None")
}

func createEgressFip(t *testing.T, c client.Client, name, vpc, address string) *unstructured.Unstructured {
	t.Helper()
	fip := fabric.OvnFip(fabric.Meta{Name: name}, name, name+"-ip")
	requireAccepted(t, c, fip)
	fip.Object["status"] = map[string]any{"ready": true, "vpc": vpc, "v4Ip": address, "v4Eip": "91.246.31.15"}
	if err := c.Status().Update(context.Background(), fip); err != nil {
		t.Fatal(err)
	}
	return fip
}

func TestNetworkSharedEgress(t *testing.T) {
	f := sharedNetworkFixture(t)
	f.addVM(t, "front", "public", "10.100.1.8")
	f.createEIP(t, "public", "", vmTarget("front"))
	requireNetworkEgress(t, f, "Shared")
	vpc := VpcName(f.network.Name)
	observed := createEgressFip(t, f.c, "front", vpc, "10.100.1.9")
	lb := fabric.RouterLBRule(fabric.Meta{Name: "http"}, "frontend", vpc, f.namespace, []string{"10.100.1.6", "10.100.1.5"},
		[]fabric.RouterLBPort{{Name: "web", Protocol: "TCP", Port: 80, TargetPort: 8080}})
	requireAccepted(t, f.c, lb)
	fip := map[string]any{"priority": int64(30000), "action": "allow", "match": "ip4.src == {10.100.1.9}"}
	requireNetworkEgress(t, f, "Shared", fip, map[string]any{"priority": int64(29000), "action": "allow", "match": "ip4.src == {10.100.1.5, 10.100.1.6} && tcp.src == 8080"})
	if err := unstructured.SetNestedStringSlice(lb.Object, []string{"10.100.1.6"}, "spec", "endpoints"); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Update(context.Background(), lb); err != nil {
		t.Fatal(err)
	}
	requireNetworkEgress(t, f, "Shared", fip, map[string]any{"priority": int64(29000), "action": "allow", "match": "ip4.src == {10.100.1.6} && tcp.src == 8080"})
	for _, obj := range []*unstructured.Unstructured{observed, lb} {
		if err := f.c.Delete(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
	}
	requireNetworkEgress(t, f, "Shared")
}

func TestNetworkGatewaySwitchesToDedicated(t *testing.T) {
	f := sharedNetworkFixture(t)
	requireNetworkEgress(t, f, "Shared")
	gateway := internetGatewayFor(f.namespace, "gw", f.network.Name, "ip")
	gateway.Spec.SubnetRef = "default"
	requireAccepted(t, f.c, gateway)
	requireNetworkEgress(t, f, "Shared")
	gateway.Status.Conditions = withCondition(nil, trueCondition(commonv1.ConditionReady, gateway.Generation, ReasonProgrammed))
	if err := f.c.Status().Update(context.Background(), gateway); err != nil {
		t.Fatal(err)
	}
	requireNetworkEgress(t, f, "Dedicated")
	if err := f.c.Delete(context.Background(), gateway); err != nil {
		t.Fatal(err)
	}
	requireNetworkEgress(t, f, "Shared")
}

func TestNetworkPrivateEgress(t *testing.T) {
	f := sharedNetworkFixture(t)
	requireNetworkEgress(t, f, "Shared")
	network := getNetwork(t, f.c, f.network.Name)
	network.Spec.InternetAccess = "Private"
	if err := f.c.Update(context.Background(), &network); err != nil {
		t.Fatal(err)
	}
	requireNetworkEgress(t, f, "Private")
}

func TestNetworkEgressDisabledRemovesPolicies(t *testing.T) {
	f := sharedNetworkFixture(t)
	createEgressFip(t, f.c, "front", VpcName(f.network.Name), "10.100.1.8")
	requireNetworkEgress(t, f, "Shared", map[string]any{"priority": int64(30000), "action": "allow", "match": "ip4.src == {10.100.1.8}"})
	setSetting(t, "network.egress.addresses", "")
	requireNetworkEgress(t, f, "None")
}

func TestEgressRouterWatch(t *testing.T) {
	scheme, err := testScheme()
	if err != nil {
		t.Fatal(err)
	}
	external := networkOf("external", "acme", "10.100.0.0/16")
	external.Spec.EnableExternal = true
	internal := networkOf("internal", "acme", "10.101.0.0/16")
	pending := egressRouterVpc()
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(pending).WithObjects(pending, external, internal).Build()
	markEgressRouterStandby(t, c)
	ready := vpcOf(t, c, EgressVpcName)
	watch := EgressVpcChanged()
	if !watch.Create(event.CreateEvent{Object: pending}) || !watch.Delete(event.DeleteEvent{Object: ready}) {
		t.Fatal("the watch must detect creation and deletion of the egress Vpc")
	}
	if watch.Create(event.CreateEvent{Object: newObject(fabric.VpcGVK, "other")}) {
		t.Fatal("an unrelated Vpc triggered the egress watch")
	}
	changed := func(old, current client.Object) bool {
		return watch.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: current})
	}
	foreign := ready.DeepCopy()
	foreign.SetLabels(nil)
	if !changed(pending, ready) || !changed(ready, pending) || !changed(ready, foreign) || changed(ready, ready) {
		t.Fatal("the watch must detect changes in standby and underlay ownership")
	}
	if err := fabrictest.SetVpcSubnets(t.Context(), c, EgressVpcName, EgressManagedSubnetName); err != nil {
		t.Fatal(err)
	}
	attached := vpcOf(t, c, EgressVpcName)
	if !changed(ready, attached) || !changed(attached, ready) || changed(attached, attached) {
		t.Fatal("the watch must detect changes in the Vpc subnets")
	}
	if got := externalNetworks(c)(context.Background(), ready); !reflect.DeepEqual(got, []reconcile.Request{requestOf("", external.Name)}) {
		t.Fatalf("expected only the external Network, got %v", got)
	}
}

func readyEgressClient(t *testing.T, cfg Config) client.Client {
	t.Helper()
	scheme, err := testScheme()
	if err != nil {
		t.Fatal(err)
	}
	router := egressRouterVpc()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(router).WithStatusSubresource(router,
		newObject(fabric.OvnEipGVK, ""), newObject(fabric.OvnSnatRuleGVK, ""), newObject(fabric.OvnFipGVK, "")).Build()
	markEgressRouterStandby(t, c)
	readyEgressDependencies(t, c, cfg)
	return c
}

func TestEgressInputsWaitForRouterDependencies(t *testing.T) {
	ctx := context.Background()
	in := sharedVpcInput(t)
	c := readyEgressClient(t, in.Config)
	r := NetworkReconciler{Client: c}
	check := func(want bool) {
		t.Helper()
		if err := r.egressInputs(ctx, &in); err != nil {
			t.Fatal(err)
		}
		if in.EgressReady != want || (EgressMode(in) == "Shared") != want {
			t.Fatalf("ready %t, mode %s, want ready %t", in.EgressReady, EgressMode(in), want)
		}
	}
	check(true)
	port, err := getObject(ctx, c, fabric.OvnEipGVK, "bedrock-egress-provider-services")
	if err != nil {
		t.Fatal(err)
	}
	port.Object["status"] = map[string]any{"ready": false, "v4Ip": "100.66.0.2"}
	if err := c.Status().Update(ctx, port); err != nil {
		t.Fatal(err)
	}
	check(false)
	if err := fabrictest.MarkEipAllocated(ctx, c, port.GetName(), "100.66.0.3"); err != nil {
		t.Fatal(err)
	}
	check(false)
	if err := fabrictest.MarkEipAllocated(ctx, c, port.GetName(), "100.66.0.2"); err != nil {
		t.Fatal(err)
	}
	check(true)
	for _, name := range []string{"bedrock-egress-snat-100-67-0-192-26-91-246-31-2", "bedrock-egress-managed-snat-91-246-31-9", "bedrock-egress-managed-services-snat"} {
		rule, err := getObject(ctx, c, fabric.OvnSnatRuleGVK, name)
		if err != nil {
			t.Fatal(err)
		}
		rule.Object["status"] = map[string]any{"ready": false}
		if err := c.Status().Update(ctx, rule); err != nil {
			t.Fatal(err)
		}
		check(false)
		if err := fabrictest.MarkSnatRuleReady(ctx, c, name); err != nil {
			t.Fatal(err)
		}
		check(true)
	}
	requireAccepted(t, c, fabric.OvnSnatRule(underlayMeta("OvnSnatRule", "unrelated"), "eip", "other", "10.0.0.0/8"))
	check(true)
	in.Config.Egress.Addresses[0], in.Config.Egress.Addresses[1] = in.Config.Egress.Addresses[1], in.Config.Egress.Addresses[0]
	check(false)
	in.Config = sharedVpcInput(t).Config
	in.Config.Egress.BlockPrefix = 25
	check(false)
	r.Client = readyEgressClient(t, in.Config)
	check(true)
	r.Client = c
	in.Config = sharedVpcInput(t).Config
	if err := deleteObject(ctx, c, fabric.OvnSnatRuleGVK, "bedrock-egress-snat-100-67-0-0-26-91-246-31-9"); err != nil {
		t.Fatal(err)
	}
	check(false)
}

func TestEgressRouterWaitsForManagedSubnetAndTransit(t *testing.T) {
	ctx := t.Context()
	cfg := sharedVpcInput(t).Config
	c := readyEgressClient(t, cfg)
	check := func(missing string) {
		t.Helper()
		ready, message, err := EgressRouterReady(ctx, c, cfg)
		if err != nil || ready != (missing == "") || !strings.Contains(message, missing) {
			t.Fatalf("waiting for %q: ready %t, message %q, error %v", missing, ready, message, err)
		}
	}
	if err := fabrictest.SetVpcSubnets(ctx, c, EgressVpcName, "other"); err != nil {
		t.Fatal(err)
	}
	check(EgressManagedSubnetName)
	if err := fabrictest.SetVpcSubnets(ctx, c, EgressVpcName, "other", EgressManagedSubnetName); err != nil {
		t.Fatal(err)
	}
	check("")
	const name = "bedrock-egress-provider-transit"
	port, err := getObject(ctx, c, fabric.OvnEipGVK, name)
	if err != nil {
		t.Fatal(err)
	}
	for field, wrong := range map[string]string{"type": "nat", "externalSubnet": "provider-other"} {
		spec := port.Object["spec"].(map[string]any)
		correct := spec[field]
		spec[field] = wrong
		if err := c.Update(ctx, port); err != nil {
			t.Fatal(err)
		}
		check(name)
		port.Object["spec"].(map[string]any)[field] = correct
		if err := c.Update(ctx, port); err != nil {
			t.Fatal(err)
		}
		check("")
	}
	for _, status := range []map[string]any{{"ready": false, "v4Ip": "100.65.0.2"}, {"ready": true}} {
		port.Object["status"] = status
		if err := c.Status().Update(ctx, port); err != nil {
			t.Fatal(err)
		}
		check(name)
	}
	if err := c.Delete(ctx, port); err != nil {
		t.Fatal(err)
	}
	check(name)
}

func TestEgressNATWatch(t *testing.T) {
	scheme, err := testScheme()
	if err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	putSetting(t, c, keyBGPTransit, "wan-east")
	watch := EgressNATChanged(c)
	changed := func(old, current client.Object) bool {
		return watch.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: current})
	}
	transit := fabric.OvnEipLRP(fabric.Meta{Name: "bedrock-egress-provider-wan-east"}, "provider-wan-east")
	ready := transit.DeepCopy()
	ready.Object["status"] = map[string]any{"ready": true, "v4Ip": "100.65.0.2"}
	wrong := ready.DeepCopy()
	wrong.Object["spec"].(map[string]any)["externalSubnet"] = "provider-other"
	if !watch.Create(event.CreateEvent{Object: transit}) || !watch.Delete(event.DeleteEvent{Object: ready}) ||
		!changed(transit, ready) || !changed(ready, wrong) || changed(ready, ready) {
		t.Fatal("the watch must detect the unlabelled transit OvnEip by name")
	}
	for _, obj := range []*unstructured.Unstructured{
		fabric.OvnEipLRPAt(underlayMeta("OvnEip", "bedrock-egress-provider-services"), "provider-services", "100.66.0.2"),
		fabric.OvnSnatRule(underlayMeta("OvnSnatRule", managedServicesSNAT), "eip", EgressVpcName, "100.88.0.0/16"),
	} {
		ready := obj.DeepCopy()
		ready.Object["status"] = map[string]any{"ready": true}
		foreign := ready.DeepCopy()
		foreign.SetLabels(nil)
		other := ready.DeepCopy()
		other.SetName("other")
		if !watch.Create(event.CreateEvent{Object: obj}) || !watch.Delete(event.DeleteEvent{Object: ready}) ||
			watch.Create(event.CreateEvent{Object: foreign}) || watch.Delete(event.DeleteEvent{Object: other}) {
			t.Errorf("incorrect create/delete filter for %s", identity(obj))
		}
		if !changed(obj, ready) || !changed(ready, obj) || !changed(ready, foreign) || !changed(foreign, ready) || changed(ready, ready) {
			t.Errorf("incorrect update filter for %s", identity(obj))
		}
		if obj.GroupVersionKind() == fabric.OvnEipGVK {
			tearingDown := ready.DeepCopy()
			tearingDown.SetAnnotations(map[string]string{egressTeardownAnnotation: "true"})
			if !changed(ready, tearingDown) {
				t.Fatal("the watch missed the start of egress teardown")
			}
			allocated := ready.DeepCopy()
			allocated.Object["status"] = map[string]any{"ready": true, "v4Ip": "100.66.0.2"}
			if !changed(ready, allocated) {
				t.Error("ignored address change")
			}
		}
	}
}

func TestEgressInputsUseObservedFabricSources(t *testing.T) {
	ctx := context.Background()
	in := sharedVpcInput(t)
	in.Network.Name = "3-acme"
	vpc := VpcName(in.Network.Name)
	c := readyEgressClient(t, in.Config)
	r := NetworkReconciler{Client: c}
	requireAccepted(t, c, fabric.Vpc(fabric.Meta{Name: vpc, Labels: ObjectLabels("Network", in.Network.Name, "acme", "")}, fabric.VpcSpec{}))
	fip := createEgressFip(t, c, "front", vpc, "10.100.1.8")
	createEgressFip(t, c, "duplicate", vpc, "10.100.1.8")
	createEgressFip(t, c, "other", "other", "10.100.1.7")
	requireAccepted(t, c, fabric.OvnFip(fabric.Meta{Name: "pending"}, "public", "unresolved"))
	explicit := newObject(fabric.OvnFipGVK, "explicit")
	explicit.Object["spec"] = map[string]any{"vpc": vpc, "v4Ip": "10.100.1.3", "ovnEip": "eip"}
	requireAccepted(t, c, explicit)
	ports := []fabric.RouterLBPort{{Protocol: "TCP", Port: 80, TargetPort: 8080}, {Protocol: "UDP", Port: 53, TargetPort: 5353}}
	lb := fabric.RouterLBRule(fabric.Meta{Name: "web"}, "eip", vpc, "project", []string{"10.100.1.6", "10.100.1.5", "10.100.1.6", "::1"}, ports)
	requireAccepted(t, c, lb)
	requireAccepted(t, c, fabric.RouterLBRule(fabric.Meta{Name: "foreign"}, "eip", "other", "project", []string{"10.100.1.9"}, ports))
	if err := r.egressInputs(ctx, &in); err != nil {
		t.Fatal(err)
	}
	wantLB := []LBSource{
		{Protocol: "TCP", Addresses: []string{"10.100.1.5", "10.100.1.6"}, Port: 8080},
		{Protocol: "UDP", Addresses: []string{"10.100.1.5", "10.100.1.6"}, Port: 5353},
	}
	if !reflect.DeepEqual(in.FIPSources, []string{"10.100.1.3", "10.100.1.8"}) || !reflect.DeepEqual(in.LBSources, wantLB) {
		t.Fatalf("FIP sources %v, LB sources %+v", in.FIPSources, in.LBSources)
	}
	for _, obj := range []client.Object{fip, explicit, lb, internetGatewayFor("project", "gw", in.Network.Name, "ip")} {
		if got := egressNetworks(c)(ctx, obj); !reflect.DeepEqual(got, []reconcile.Request{requestOf("", in.Network.Name)}) {
			t.Errorf("%T %s enqueued %v, want %s", obj, obj.GetName(), got, in.Network.Name)
		}
	}
	if err := c.Delete(ctx, lb); err != nil {
		t.Fatal(err)
	}
	if err := r.egressInputs(ctx, &in); err != nil || len(in.LBSources) != 0 {
		t.Fatalf("deleted RouterLBRule: sources %v, error %v", in.LBSources, err)
	}
}

func TestEgressGatewayRequiresTheOldestOfTheTenantToBeReady(t *testing.T) {
	scheme, err := testScheme()
	if err != nil {
		t.Fatal(err)
	}
	owned := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "project", Labels: map[string]string{commonv1.LabelTenant: "acme"}}}
	foreign := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "foreign", Labels: map[string]string{commonv1.LabelTenant: "other"}}}
	blocker := internetGatewayFor("project", "a", "acme", "first")
	ready := internetGatewayFor("project", "b", "acme", "second")
	ready.Status.Conditions = withCondition(nil, trueCondition(commonv1.ConditionReady, 1, ReasonProgrammed))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(owned, foreign, blocker, ready, internetGatewayFor("foreign", "a", "acme", "ip")).Build()
	r := NetworkReconciler{Client: c}
	ctx := context.Background()
	network := sharedVpcInput(t).Network
	if served, err := r.readyGateway(ctx, network); err != nil || served {
		t.Fatalf("a younger gateway cannot take over: served %t, error %v", served, err)
	}
	if err := c.Delete(ctx, blocker); err != nil {
		t.Fatal(err)
	}
	if served, err := r.readyGateway(ctx, network); err != nil || !served {
		t.Fatalf("the other tenant cannot block the gateway: served %t, error %v", served, err)
	}
}

func vpcOf(t *testing.T, c client.Client, name string) *unstructured.Unstructured {
	t.Helper()
	vpc, err := getObject(context.Background(), c, fabric.VpcGVK, name)
	if err != nil {
		t.Fatal(err)
	}
	return vpc
}

func TestNetworkReconcilerCreatesVpc(t *testing.T) {
	c := cleanEnv(t)
	network := createNetwork(t, c)
	result := reconcileNetwork(t, c, network.Name)
	if result.RequeueAfter != waitRequeue {
		t.Fatalf("result %+v", result)
	}
	vpc := vpcOf(t, c, network.Name)
	labels := vpc.GetLabels()
	if labels[commonv1.LabelKind] != "Network" || labels[commonv1.LabelName] != network.Name || labels[commonv1.LabelTenant] != "acme" || labels[LabelManaged] != "true" {
		t.Fatalf("labels %v", labels)
	}
	if external, _, _ := unstructured.NestedBool(vpc.Object, "spec", "enableExternal"); external {
		t.Fatal("a private Network has no external connection")
	}
	for _, field := range []string{"extraExternalSubnets", "staticRoutes", "vpcPeerings"} {
		if list, _, _ := unstructured.NestedSlice(vpc.Object, "spec", field); len(list) != 0 {
			t.Fatalf("a private Network has no %s, got %v", field, list)
		}
	}
	if _, uid, ok := OwnerOf(vpc); !ok || uid != network.UID {
		t.Fatal("owner annotations are missing")
	}
	got := getNetwork(t, c, network.Name)
	requireCondition(t, got.Status.Conditions, commonv1.ConditionReady, metav1.ConditionFalse, ReasonVpcPending)
	if got.Status.VPC != network.Name || got.Status.ObservedGeneration != got.Generation {
		t.Fatalf("status %+v", got.Status)
	}
	if err := fabrictest.MarkVpcStandby(context.Background(), c, network.Name); err != nil {
		t.Fatal(err)
	}
	if result := reconcileNetwork(t, c, network.Name); result.RequeueAfter != 0 {
		t.Fatalf("a ready Network needs no requeue: %+v", result)
	}
	requireCondition(t, getNetwork(t, c, network.Name).Status.Conditions, commonv1.ConditionReady, metav1.ConditionTrue, ReasonVpcReady)
}

func planeSubnetOf(t *testing.T, c client.Client, network string) *unstructured.Unstructured {
	t.Helper()
	subnet, err := getObject(context.Background(), c, fabric.SubnetGVK, LBSubnetName(network))
	if err != nil {
		t.Fatal(err)
	}
	return subnet
}

func TestNetworkReconcilerCreatesTheLoadBalancerPlaneSubnet(t *testing.T) {
	c := cleanEnv(t)
	network := createNetwork(t, c)
	reconcileNetwork(t, c, network.Name)
	subnet := planeSubnetOf(t, c, network.Name)
	want := map[string]any{
		"protocol": "IPv4", "vpc": network.Name, "cidrBlock": "100.69.0.0/24", "gateway": "100.69.0.1",
		"gatewayType": "distributed", "natOutgoing": false, "disableGatewayCheck": true,
		"excludeIps": []any{"100.69.0.1"}, "mtu": int64(1500),
	}
	if got, _, _ := unstructured.NestedMap(subnet.Object, "spec"); !reflect.DeepEqual(got, want) {
		t.Fatalf("spec %v", got)
	}
	labels := subnet.GetLabels()
	if labels[commonv1.LabelKind] != "Network" || labels[commonv1.LabelName] != network.Name || labels[LabelManaged] != "true" {
		t.Fatalf("labels %v", labels)
	}
	if _, uid, ok := OwnerOf(subnet); !ok || uid != network.UID {
		t.Fatal("owner annotations are missing")
	}
	var subnets networkv1.SubnetList
	if err := c.List(context.Background(), &subnets); err != nil || len(subnets.Items) != 0 {
		t.Fatalf("the plane has no Bedrock Subnet: %d, %v", len(subnets.Items), err)
	}
}

func TestNetworkReconcilerCreatesThePlaneForEveryNetwork(t *testing.T) {
	c := cleanEnv(t)
	publicSettings(t)
	private, external := createNetwork(t, c), createExternalNetwork(t, c)
	reconcileNetwork(t, c, private.Name)
	reconcileNetwork(t, c, external.Name)
	for _, name := range []string{private.Name, external.Name} {
		if got := nestedString(t, planeSubnetOf(t, c, name), "spec", "vpc"); got != name {
			t.Fatalf("plane of %s sits in the Vpc %q", name, got)
		}
	}
}

func TestNetworkReconcilerFollowsTheLoadBalancerPlaneSettings(t *testing.T) {
	c := cleanEnv(t)
	setSetting(t, "network.load-balancer.cidr", "100.70.0.0/16")
	setSetting(t, "network.load-balancer.gateway", "100.70.0.1")
	network := createNetwork(t, c)
	reconcileNetwork(t, c, network.Name)
	subnet := planeSubnetOf(t, c, network.Name)
	if nestedString(t, subnet, "spec", "cidrBlock") != "100.70.0.0/16" || nestedString(t, subnet, "spec", "gateway") != "100.70.0.1" {
		t.Fatalf("spec %v", subnet.Object["spec"])
	}
	if excluded, _, _ := unstructured.NestedStringSlice(subnet.Object, "spec", "excludeIps"); !reflect.DeepEqual(excluded, []string{"100.70.0.1"}) {
		t.Fatalf("excludeIps %v", excluded)
	}
}

func TestNetworkReconcilerKeepsAForeignSubnetOfThePlaneName(t *testing.T) {
	c := cleanEnv(t)
	network := createNetwork(t, c)
	foreign := fabric.PlaneSubnet(fabric.Meta{Name: LBSubnetName(network.Name)}, network.Name, "100.99.0.0/24", "100.99.0.1")
	if err := c.Create(context.Background(), foreign); err != nil {
		t.Fatal(err)
	}
	reconcileNetwork(t, c, network.Name)
	if got := nestedString(t, planeSubnetOf(t, c, network.Name), "spec", "cidrBlock"); got != "100.99.0.0/24" {
		t.Fatalf("a foreign Subnet must stay untouched, cidr %q", got)
	}
	requireCondition(t, getNetwork(t, c, network.Name).Status.Conditions, commonv1.ConditionReady, metav1.ConditionFalse, ReasonFabricConflict)
}

func TestNetworkDeletionRemovesThePlaneSubnet(t *testing.T) {
	c := cleanEnv(t)
	ctx := context.Background()
	network := createNetwork(t, c)
	reconcileNetwork(t, c, network.Name)
	if err := c.Delete(ctx, &network); err != nil {
		t.Fatal(err)
	}
	reconcileNetwork(t, c, network.Name)
	if _, err := getObject(ctx, c, fabric.SubnetGVK, LBSubnetName(network.Name)); !apierrors.IsNotFound(err) {
		t.Fatalf("the plane Subnet must be deleted: %v", err)
	}
	if _, err := getObject(ctx, c, fabric.VpcGVK, network.Name); !apierrors.IsNotFound(err) {
		t.Fatalf("the Vpc must be deleted: %v", err)
	}
}

func TestNetworkReconcilerAcceptsEveryPrivateRange(t *testing.T) {
	c := cleanEnv(t)
	network := networkOfRanges(unique(t, "net"), "acme", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")
	requireAccepted(t, c, network)
	reconcileNetwork(t, c, network.Name)
	vpcOf(t, c, network.Name)
	requireCondition(t, getNetwork(t, c, network.Name).Status.Conditions, commonv1.ConditionReady, metav1.ConditionFalse, ReasonVpcPending)
}

func TestNetworkReconcilerRefusesARangeInAReservedRange(t *testing.T) {
	c := cleanEnv(t)
	setSetting(t, "network.reserved-cidrs", "100.64.0.0/10,172.16.8.0/24")
	cases := map[string]*networkv1.Network{
		"cgnat":  networkOfRanges(unique(t, "net"), "acme", "10.100.0.0/16", "100.100.0.0/16"),
		"inside": networkOfRanges(unique(t, "net"), "acme", "172.16.0.0/16"),
		"old":    networkOf(unique(t, "net"), "acme", "100.64.0.0/16"),
	}
	for name, network := range cases {
		t.Run(name, func(t *testing.T) {
			requireAccepted(t, c, network)
			reconcileNetwork(t, c, network.Name)
			got := getNetwork(t, c, network.Name)
			requireCondition(t, got.Status.Conditions, commonv1.ConditionReady, metav1.ConditionFalse, ReasonCIDRReserved)
			message := meta.FindStatusCondition(got.Status.Conditions, commonv1.ConditionReady).Message
			if !strings.Contains(message, "Network cidr") {
				t.Fatalf("message %q", message)
			}
			if _, err := getObject(context.Background(), c, fabric.VpcGVK, network.Name); !apierrors.IsNotFound(err) {
				t.Fatalf("no Fabric Vpc expected: %v", err)
			}
		})
	}
}

func TestNetworkReconcilerRefusesARangeThatOverlapsTheLoadBalancerPlane(t *testing.T) {
	c := cleanEnv(t)
	setSetting(t, "network.reserved-cidrs", "192.0.2.0/24")
	network := networkOfRanges(unique(t, "net"), "acme", "10.100.0.0/16", "100.69.0.0/16")
	requireAccepted(t, c, network)
	reconcileNetwork(t, c, network.Name)
	got := getNetwork(t, c, network.Name)
	requireCondition(t, got.Status.Conditions, commonv1.ConditionReady, metav1.ConditionFalse, ReasonCIDRReserved)
	if message := meta.FindStatusCondition(got.Status.Conditions, commonv1.ConditionReady).Message; !strings.Contains(message, "load balancer plane") {
		t.Fatalf("message %q", message)
	}
	if _, err := getObject(context.Background(), c, fabric.VpcGVK, network.Name); !apierrors.IsNotFound(err) {
		t.Fatalf("no Fabric Vpc expected: %v", err)
	}
}

func TestNetworkReconcilerKeepsAProvisionedNetworkInAReservedRange(t *testing.T) {
	c := cleanEnv(t)
	setSetting(t, "network.reserved-cidrs", "192.0.2.0/24")
	network := networkOfRanges(unique(t, "net"), "acme", "10.100.0.0/16", "100.100.0.0/16")
	requireAccepted(t, c, network)
	reconcileNetwork(t, c, network.Name)
	if err := fabrictest.MarkVpcStandby(context.Background(), c, network.Name); err != nil {
		t.Fatal(err)
	}
	reconcileNetwork(t, c, network.Name)
	requireCondition(t, getNetwork(t, c, network.Name).Status.Conditions, commonv1.ConditionReady, metav1.ConditionTrue, ReasonVpcReady)

	setSetting(t, "network.reserved-cidrs", "100.64.0.0/10")
	reconcileNetwork(t, c, network.Name)
	got := getNetwork(t, c, network.Name).Status.Conditions
	requireCondition(t, got, commonv1.ConditionReady, metav1.ConditionTrue, ReasonVpcReady)
	requireCondition(t, got, ConditionRangePolicy, metav1.ConditionFalse, ReasonCIDRReserved)

	setSetting(t, "network.reserved-cidrs", "192.0.2.0/24")
	reconcileNetwork(t, c, network.Name)
	if meta.FindStatusCondition(getNetwork(t, c, network.Name).Status.Conditions, ConditionRangePolicy) != nil {
		t.Fatal("the RangePolicy condition must go when the ranges are fine")
	}
}

func TestNetworkReconcilerDoesNotKeepANetworkWithoutAUsableVpc(t *testing.T) {
	cases := map[string]func(*testing.T, client.Client, string){
		"owned by another Network": func(t *testing.T, c client.Client, name string) {
			changeFabricObject(t, c, fabric.VpcGVK, name, disown)
		},
		"being deleted": func(t *testing.T, c client.Client, name string) {
			changeFabricObject(t, c, fabric.VpcGVK, name, hold)
			if err := c.Delete(context.Background(), vpcOf(t, c, name)); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, spoil := range cases {
		t.Run(name, func(t *testing.T) {
			c := cleanEnv(t)
			setSetting(t, "network.reserved-cidrs", "192.0.2.0/24")
			network := networkOfRanges(unique(t, "net"), "acme", "10.100.0.0/16", "100.100.0.0/16")
			requireAccepted(t, c, network)
			reconcileNetwork(t, c, network.Name)
			spoil(t, c, network.Name)
			setSetting(t, "network.reserved-cidrs", "100.64.0.0/10")
			reconcileNetwork(t, c, network.Name)
			got := getNetwork(t, c, network.Name).Status.Conditions
			requireCondition(t, got, commonv1.ConditionReady, metav1.ConditionFalse, ReasonCIDRReserved)
			if meta.FindStatusCondition(got, ConditionRangePolicy) != nil {
				t.Fatal("a refused Network has no RangePolicy condition")
			}
		})
	}
}

func TestNetworkReconcilerRendersL2External(t *testing.T) {
	c := cleanEnv(t)
	publicSettings(t)
	network := createExternalNetwork(t, c)
	reconcileNetwork(t, c, network.Name)
	vpc := vpcOf(t, c, network.Name)
	external, _, _ := unstructured.NestedBool(vpc.Object, "spec", "enableExternal")
	subnets, _, _ := unstructured.NestedStringSlice(vpc.Object, "spec", "extraExternalSubnets")
	routes, _, _ := unstructured.NestedSlice(vpc.Object, "spec", "staticRoutes")
	if !external || len(subnets) != 1 || subnets[0] != "provider-public" || len(routes) != 1 {
		t.Fatalf("spec %v", vpc.Object["spec"])
	}
	requireCondition(t, getNetwork(t, c, network.Name).Status.Conditions, ConditionExternalReady, metav1.ConditionFalse, ReasonPending)
	ctx := context.Background()
	if err := fabrictest.MarkVpcStandby(ctx, c, network.Name); err != nil {
		t.Fatal(err)
	}
	if err := fabrictest.CreateRouterPort(ctx, c, network.Name, "provider-public", "91.246.31.5"); err != nil {
		t.Fatal(err)
	}
	reconcileNetwork(t, c, network.Name)
	requireCondition(t, getNetwork(t, c, network.Name).Status.Conditions, ConditionExternalReady, metav1.ConditionTrue, ReasonConnected)
}

const legacyPools = `[{"name":"public","interface":"b","cidr":"91.246.31.0/24","gateway":"91.246.31.1"},{"name":"backup","interface":"b","cidr":"198.51.100.0/24","gateway":"198.51.100.1"}]`

const rolePoolsAfterUpgrade = `[{"name":"public","interface":"b","cidr":"91.246.31.0/24","gateway":"91.246.31.1"},{"name":"backup","role":"platform","interface":"b","cidr":"198.51.100.0/24","gateway":"198.51.100.1"}]`

func vpcExternalSpec(t *testing.T, c client.Client, name string) ([]string, string) {
	t.Helper()
	vpc := vpcOf(t, c, name)
	return fabric.VpcSpecExternalSubnets(vpc), fabric.VpcDefaultNextHop(vpc)
}

func TestNetworkReconcilerKeepsTheAttachmentsOfAnExistingVpc(t *testing.T) {
	c := cleanEnv(t)
	setSetting(t, "network.provider-networks", legacyPools)
	network := createExternalNetwork(t, c)
	legacy := fabric.Vpc(fabric.Meta{Name: VpcName(network.Name), Labels: ObjectLabels("Network", network.Name, network.Spec.TenantRef, ""), Annotations: OwnerAnnotations(&network)}, fabric.VpcSpec{
		EnableExternal:       true,
		ExtraExternalSubnets: []string{"provider-public", "provider-backup"},
		DefaultRoute:         &fabric.StaticRoute{CIDR: "0.0.0.0/0", NextHop: "91.246.31.1"},
	})
	if err := c.Create(context.Background(), legacy); err != nil {
		t.Fatal(err)
	}
	setSetting(t, "network.provider-networks", rolePoolsAfterUpgrade)
	reconcileNetwork(t, c, network.Name)
	subnets, hop := vpcExternalSpec(t, c, network.Name)
	if len(subnets) != 2 || subnets[0] != "provider-public" || subnets[1] != "provider-backup" || hop != "91.246.31.1" {
		t.Fatalf("an existing Vpc must keep its attachments: %v via %s", subnets, hop)
	}
}

func TestNetworkReconcilerAttachesTenantPoolsToANewVpc(t *testing.T) {
	c := cleanEnv(t)
	setSetting(t, "network.provider-networks", rolePoolsAfterUpgrade)
	network := createExternalNetwork(t, c)
	reconcileNetwork(t, c, network.Name)
	subnets, hop := vpcExternalSpec(t, c, network.Name)
	if len(subnets) != 1 || subnets[0] != "provider-public" || hop != "91.246.31.1" {
		t.Fatalf("a new Vpc must attach tenant pools only: %v via %s", subnets, hop)
	}
}

func TestNetworkReconcilerL2NeedsNoFRRAgent(t *testing.T) {
	c := cleanEnv(t)
	publicSettings(t)
	network := createExternalNetwork(t, c)
	reconcileNetwork(t, c, network.Name)
	ctx := context.Background()
	if err := fabrictest.MarkVpcStandby(ctx, c, network.Name); err != nil {
		t.Fatal(err)
	}
	if err := fabrictest.CreateRouterPort(ctx, c, network.Name, "provider-public", "91.246.31.5"); err != nil {
		t.Fatal(err)
	}
	reconcileNetwork(t, c, network.Name)
	requireCondition(t, getNetwork(t, c, network.Name).Status.Conditions, ConditionExternalReady, metav1.ConditionTrue, ReasonConnected)
}

func bgpConnectedNetwork(t *testing.T, c client.Client) networkv1.Network {
	t.Helper()
	bgpSettings(t)
	network := createExternalNetwork(t, c)
	reconcileNetwork(t, c, network.Name)
	ctx := context.Background()
	if err := fabrictest.MarkVpcStandby(ctx, c, network.Name); err != nil {
		t.Fatal(err)
	}
	if err := fabrictest.CreateRouterPort(ctx, c, network.Name, "provider-transit", "192.0.2.11"); err != nil {
		t.Fatal(err)
	}
	return network
}

func TestNetworkReconcilerBGPReportsAMissingFRRAgent(t *testing.T) {
	c := cleanEnv(t)
	network := bgpConnectedNetwork(t, c)
	reconcileNetwork(t, c, network.Name)
	requireCondition(t, getNetwork(t, c, network.Name).Status.Conditions, ConditionExternalReady, metav1.ConditionFalse, ReasonFRRAgentMissing)
	installFRRAgent(t, c, 0)
	reconcileNetwork(t, c, network.Name)
	requireCondition(t, getNetwork(t, c, network.Name).Status.Conditions, ConditionExternalReady, metav1.ConditionFalse, ReasonFRRAgentMissing)
}

func TestNetworkReconcilerBGPConnectsWithAReadyFRRAgent(t *testing.T) {
	c := cleanEnv(t)
	network := bgpConnectedNetwork(t, c)
	installFRRAgent(t, c, 1)
	reconcileNetwork(t, c, network.Name)
	requireCondition(t, getNetwork(t, c, network.Name).Status.Conditions, ConditionExternalReady, metav1.ConditionTrue, ReasonConnected)
}

func TestNetworkReconcilerReportsNoProviderNetwork(t *testing.T) {
	c := cleanEnv(t)
	network := createExternalNetwork(t, c)
	reconcileNetwork(t, c, network.Name)
	requireCondition(t, getNetwork(t, c, network.Name).Status.Conditions, ConditionExternalReady, metav1.ConditionFalse, ReasonNoProviderNetwork)
}

func TestNetworkReconcilerWithoutExternalHasNoExternalCondition(t *testing.T) {
	c := cleanEnv(t)
	network := createNetwork(t, c)
	reconcileNetwork(t, c, network.Name)
	if meta.FindStatusCondition(getNetwork(t, c, network.Name).Status.Conditions, ConditionExternalReady) != nil {
		t.Fatal("a private Network has no ExternalReady condition")
	}
}

func vrfOf(t *testing.T, c client.Client, name string) int64 {
	t.Helper()
	id, _, _ := unstructured.NestedInt64(vpcOf(t, c, name).Object, "spec", "dynamicRouting", "vrfId")
	return id
}

func TestNetworkReconcilerBGPKeepsTheVrfIDStable(t *testing.T) {
	c := cleanEnv(t)
	bgpSettings(t)
	first := createExternalNetwork(t, c)
	second := createExternalNetwork(t, c)
	reconcileNetwork(t, c, first.Name)
	reconcileNetwork(t, c, second.Name)
	a, b := vrfOf(t, c, first.Name), vrfOf(t, c, second.Name)
	if a < 1000 || b < 1000 || a == b {
		t.Fatalf("ids %d %d", a, b)
	}
	reconcileNetwork(t, c, first.Name)
	if vrfOf(t, c, first.Name) != a || getNetwork(t, c, first.Name).Annotations[AnnotationVrfID] == "" {
		t.Fatal("the id must not change")
	}
}

func TestNetworkReconcilerBGPSetsBfdAndLocalOnly(t *testing.T) {
	c := cleanEnv(t)
	bgpSettings(t)
	network := createExternalNetwork(t, c)
	reconcileNetwork(t, c, network.Name)
	vpc := vpcOf(t, c, network.Name)
	bfd, _, _ := unstructured.NestedBool(vpc.Object, "spec", "enableBfd")
	localOnly, _, _ := unstructured.NestedBool(vpc.Object, "spec", "dynamicRouting", "localOnly")
	if !bfd || !localOnly {
		t.Fatalf("enableBfd %v localOnly %v", bfd, localOnly)
	}
}

func TestNetworkReconcilerBGPSkipsIDsUsedByForeignVpcs(t *testing.T) {
	c := cleanEnv(t)
	bgpSettings(t)
	foreign := fabric.Vpc(fabric.Meta{Name: unique(t, "foreign")}, fabric.VpcSpec{EnableExternal: true, ExtraExternalSubnets: []string{"x"}, Dynamic: &fabric.DynamicRouting{VrfID: 1000, ExternalSubnet: "x", Redistribute: []string{"nat"}}})
	if err := c.Create(context.Background(), foreign); err != nil {
		t.Fatal(err)
	}
	network := createExternalNetwork(t, c)
	reconcileNetwork(t, c, network.Name)
	if got := vrfOf(t, c, network.Name); got != 1001 {
		t.Fatalf("id %d", got)
	}
}

func TestNetworkReconcilerReportsFabricConflict(t *testing.T) {
	c := cleanEnv(t)
	network := createNetwork(t, c)
	foreign := fabric.Vpc(fabric.Meta{Name: network.Name, Annotations: map[string]string{AnnotationOwnerName: "someone", AnnotationOwnerUID: "other-uid"}}, fabric.VpcSpec{EnableExternal: true, ExtraExternalSubnets: []string{"x"}})
	if err := c.Create(context.Background(), foreign); err != nil {
		t.Fatal(err)
	}
	reconcileNetwork(t, c, network.Name)
	requireCondition(t, getNetwork(t, c, network.Name).Status.Conditions, commonv1.ConditionReady, metav1.ConditionFalse, ReasonFabricConflict)
	if external, _, _ := unstructured.NestedBool(vpcOf(t, c, network.Name).Object, "spec", "enableExternal"); !external {
		t.Fatal("the foreign Vpc must stay untouched")
	}
}

func TestNetworkReconcilerListsAcceptedSubnetsInStatus(t *testing.T) {
	c := cleanEnv(t)
	network := createNetwork(t, c)
	ns := newNamespace(t, "acme", unique(t, "p"))
	for _, s := range []*networkv1.Subnet{
		policySubnet(ns, "a-old", network.Name, "10.100.1.0/24"),
		policySubnet(ns, "b-young", network.Name, "10.100.1.128/25"),
		policySubnet(ns, "c-outside", network.Name, "10.200.0.0/24"),
		policySubnet(ns, "d-elsewhere", "other-network", "10.100.9.0/24"),
	} {
		requireAccepted(t, c, s)
	}
	reconcileNetwork(t, c, network.Name)
	got := getNetwork(t, c, network.Name).Status.Subnets
	if len(got) != 1 || got[0].Name != "a-old" || got[0].Namespace != ns || got[0].CIDR != "10.100.1.0/24" {
		t.Fatalf("status subnets %+v", got)
	}
}

func TestNetworkDeletionWaitsForSubnets(t *testing.T) {
	c := cleanEnv(t)
	ctx := context.Background()
	network := createNetwork(t, c)
	ns := newNamespace(t, "acme", unique(t, "p"))
	subnet := policySubnet(ns, "keep", network.Name, "10.100.1.0/24")
	requireAccepted(t, c, subnet)
	reconcileNetwork(t, c, network.Name)
	if err := c.Delete(ctx, &network); err != nil {
		t.Fatal(err)
	}
	result := reconcileNetwork(t, c, network.Name)
	if result.RequeueAfter != terminatingRequeue {
		t.Fatalf("result %+v", result)
	}
	requireCondition(t, getNetwork(t, c, network.Name).Status.Conditions, commonv1.ConditionReady, metav1.ConditionFalse, ReasonTerminating)
	if _, err := getObject(ctx, c, fabric.VpcGVK, network.Name); err != nil {
		t.Fatal("the Vpc must stay while Subnets remain")
	}
	if err := c.Delete(ctx, subnet); err != nil {
		t.Fatal(err)
	}
	reconcileNetwork(t, c, network.Name)
	if _, err := getObject(ctx, c, fabric.VpcGVK, network.Name); !apierrors.IsNotFound(err) {
		t.Fatalf("the Vpc must be deleted: %v", err)
	}
	var gone networkv1.Network
	if err := c.Get(ctx, client.ObjectKey{Name: network.Name}, &gone); !apierrors.IsNotFound(err) {
		t.Fatalf("the finalizer must be gone: %v", err)
	}
}

func TestNetworkDeletionNamesTheLoadBalancersThatHoldThePlane(t *testing.T) {
	c := cleanEnv(t)
	ctx := context.Background()
	network := createNetwork(t, c)
	reconcileNetwork(t, c, network.Name)
	balancer := &networkv1.LoadBalancer{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "acme-shop", UID: "balancer-uid"}}
	vip := fabric.Vip(fabric.Meta{Name: "acme-shop-web-vip", Annotations: OwnerAnnotations(balancer)}, "acme-shop", LBSubnetName(network.Name))
	if err := c.Create(ctx, vip); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, &network); err != nil {
		t.Fatal(err)
	}
	if result := reconcileNetwork(t, c, network.Name); result.RequeueAfter != terminatingRequeue {
		t.Fatalf("result %+v", result)
	}
	got := getNetwork(t, c, network.Name)
	requireCondition(t, got.Status.Conditions, commonv1.ConditionReady, metav1.ConditionFalse, ReasonTerminating)
	if message := meta.FindStatusCondition(got.Status.Conditions, commonv1.ConditionReady).Message; !strings.Contains(message, "acme-shop/web") {
		t.Fatalf("the message must name the load balancer: %q", message)
	}
	if _, err := getObject(ctx, c, fabric.SubnetGVK, LBSubnetName(network.Name)); err != nil {
		t.Fatalf("the plane Subnet must stay while a Vip holds it: %v", err)
	}
	if err := c.Delete(ctx, vip); err != nil {
		t.Fatal(err)
	}
	reconcileNetwork(t, c, network.Name)
	if err := c.Get(ctx, client.ObjectKey{Name: network.Name}, &networkv1.Network{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the Network must go once the plane is free: %v", err)
	}
}

func TestNetworkDeletionReportsAPlaneThatFabricKeeps(t *testing.T) {
	c := cleanEnv(t)
	ctx := context.Background()
	network := createNetwork(t, c)
	reconcileNetwork(t, c, network.Name)
	changeFabricObject(t, c, fabric.SubnetGVK, LBSubnetName(network.Name), hold)
	if err := c.Delete(ctx, &network); err != nil {
		t.Fatal(err)
	}
	if result := reconcileNetwork(t, c, network.Name); result.RequeueAfter != terminatingRequeue {
		t.Fatalf("result %+v", result)
	}
	got := getNetwork(t, c, network.Name)
	requireCondition(t, got.Status.Conditions, commonv1.ConditionReady, metav1.ConditionFalse, ReasonTerminating)
	if message := meta.FindStatusCondition(got.Status.Conditions, commonv1.ConditionReady).Message; !strings.Contains(message, LBSubnetName(network.Name)) {
		t.Fatalf("the message must name the plane Subnet: %q", message)
	}
}

func TestNetworkReconcilerIgnoresForeignVpcs(t *testing.T) {
	c := cleanEnv(t)
	foreign := fabric.Vpc(fabric.Meta{Name: unique(t, "ovn-foreign")}, fabric.VpcSpec{})
	if err := c.Create(context.Background(), foreign); err != nil {
		t.Fatal(err)
	}
	network := createNetwork(t, c)
	reconcileNetwork(t, c, network.Name)
	if err := c.Delete(context.Background(), &network); err != nil {
		t.Fatal(err)
	}
	reconcileNetwork(t, c, network.Name)
	if _, err := getObject(context.Background(), c, fabric.VpcGVK, foreign.GetName()); err != nil {
		t.Fatalf("a foreign Vpc must survive: %v", err)
	}
}

type foreignFixture struct {
	c         client.Client
	network   networkv1.Network
	namespace string
	intruder  string
}

func newForeignFixture(t *testing.T) foreignFixture {
	t.Helper()
	c := cleanEnv(t)
	tenant := unique(t, "zz")
	network := networkOf(unique(t, "net"), tenant, "10.100.0.0/16")
	requireAccepted(t, c, network)
	f := foreignFixture{c: c, network: *network, namespace: newNamespace(t, tenant, "prod"), intruder: newNamespace(t, unique(t, "aa"), "prod")}
	requireAccepted(t, c, policySubnet(f.intruder, "intruder", network.Name, "10.100.1.0/24"))
	return f
}

func TestNetworkReconcilerIgnoresSubnetsOfOtherTenants(t *testing.T) {
	f := newForeignFixture(t)
	requireAccepted(t, f.c, policySubnet(f.namespace, "mine", f.network.Name, "10.100.1.0/24"))
	reconcileNetwork(t, f.c, f.network.Name)
	got := getNetwork(t, f.c, f.network.Name).Status.Subnets
	if len(got) != 1 || got[0].Namespace != f.namespace {
		t.Fatalf("status subnets %+v", got)
	}
}

func TestNetworkDeletionIgnoresSubnetsOfOtherTenants(t *testing.T) {
	f := newForeignFixture(t)
	reconcileNetwork(t, f.c, f.network.Name)
	if err := f.c.Delete(context.Background(), &f.network); err != nil {
		t.Fatal(err)
	}
	reconcileNetwork(t, f.c, f.network.Name)
	var gone networkv1.Network
	if err := f.c.Get(context.Background(), client.ObjectKey{Name: f.network.Name}, &gone); !apierrors.IsNotFound(err) {
		t.Fatalf("a foreign Subnet must not block the deletion: %v", err)
	}
}

func TestNetworkReconcilerReadsVrfIDsFromTheAPI(t *testing.T) {
	c := cleanEnv(t)
	_, cfg := testEnv(t)
	scheme, err := testScheme()
	if err != nil {
		t.Fatal(err)
	}
	watching, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	blind := interceptor.NewClient(watching, interceptor.Funcs{List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if _, isNetworks := list.(*networkv1.NetworkList); isNetworks {
			return nil
		}
		if u, isUnstructured := list.(*unstructured.UnstructuredList); isUnstructured && u.GetKind() == "VpcList" {
			return nil
		}
		return cl.List(ctx, list, opts...)
	}})
	bgpSettings(t)
	first, second := createExternalNetwork(t, c), createExternalNetwork(t, c)
	reconciler := &NetworkReconciler{Client: blind, Reader: c}
	for _, name := range []string{first.Name, second.Name} {
		if _, err := reconciler.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: name}}); err != nil {
			t.Fatal(err)
		}
	}
	a, b := getNetwork(t, c, first.Name).Annotations[AnnotationVrfID], getNetwork(t, c, second.Name).Annotations[AnnotationVrfID]
	if a == "" || b == "" || a == b {
		t.Fatalf("ids %q %q", a, b)
	}
}

func pinnedNetwork(t *testing.T, c client.Client, name string, id int32) networkv1.Network {
	t.Helper()
	network := networkOf(name, "acme", "10.100.0.0/16")
	network.Spec.EnableExternal = true
	network.Spec.VrfID = ptr.To(id)
	requireAccepted(t, c, network)
	return *network
}

func requireNoVpc(t *testing.T, c client.Client, name string) {
	t.Helper()
	if _, err := getObject(context.Background(), c, fabric.VpcGVK, name); !apierrors.IsNotFound(err) {
		t.Fatalf("no Fabric Vpc expected for %s: %v", name, err)
	}
}

func TestNetworkReconcilerBGPUsesThePinnedVrfID(t *testing.T) {
	c := cleanEnv(t)
	bgpSettings(t)
	for _, id := range []int32{7, 1500, 60001} {
		network := pinnedNetwork(t, c, unique(t, "pin"), id)
		reconcileNetwork(t, c, network.Name)
		if got := vrfOf(t, c, network.Name); got != int64(id) {
			t.Fatalf("pinned %d, Vpc has %d", id, got)
		}
		if _, recorded := getNetwork(t, c, network.Name).Annotations[AnnotationVrfID]; recorded {
			t.Fatal("a pinned Network needs no recorded id")
		}
	}
}

func TestNetworkReconcilerBGPAllocatorSkipsPinnedIDs(t *testing.T) {
	c := cleanEnv(t)
	bgpSettings(t)
	pinned := pinnedNetwork(t, c, unique(t, "pin"), 1000)
	other := pinnedNetwork(t, c, unique(t, "pin"), 1001)
	free := createExternalNetwork(t, c)
	reconcileNetwork(t, c, free.Name)
	if got := vrfOf(t, c, free.Name); got != 1002 {
		t.Fatalf("id %d, pinned ids %s and %s must be skipped", got, pinned.Name, other.Name)
	}
}

func TestNetworkReconcilerRefusesAPinnedVrfIDThatAnotherNetworkHolds(t *testing.T) {
	c := cleanEnv(t)
	bgpSettings(t)
	allocated := createExternalNetwork(t, c)
	reconcileNetwork(t, c, allocated.Name)
	held := vrfOf(t, c, allocated.Name)

	late := pinnedNetwork(t, c, unique(t, "pin"), int32(held))
	reconcileNetwork(t, c, late.Name)
	got := getNetwork(t, c, late.Name)
	requireCondition(t, got.Status.Conditions, commonv1.ConditionReady, metav1.ConditionFalse, ReasonVRFInUse)
	if message := meta.FindStatusCondition(got.Status.Conditions, commonv1.ConditionReady).Message; !strings.Contains(message, allocated.Name) {
		t.Fatalf("the message must name the holder: %q", message)
	}
	requireNoVpc(t, c, late.Name)
	if vrfOf(t, c, allocated.Name) != held {
		t.Fatal("the holder must keep its id")
	}
}

func TestNetworkReconcilerTwoNetworksPinningOneIDLeaveTheOlderTheOwner(t *testing.T) {
	c := cleanEnv(t)
	bgpSettings(t)
	older := pinnedNetwork(t, c, "aaa"+unique(t, ""), 2000)
	newer := pinnedNetwork(t, c, "bbb"+unique(t, ""), 2000)
	reconcileNetwork(t, c, older.Name)
	reconcileNetwork(t, c, newer.Name)
	if got := vrfOf(t, c, older.Name); got != 2000 {
		t.Fatalf("id %d", got)
	}
	requireCondition(t, getNetwork(t, c, newer.Name).Status.Conditions, commonv1.ConditionReady, metav1.ConditionFalse, ReasonVRFInUse)
	requireNoVpc(t, c, newer.Name)
}

func TestNetworkReconcilerRefusesAPinnedVrfIDThatAForeignVpcHolds(t *testing.T) {
	c := cleanEnv(t)
	bgpSettings(t)
	foreign := fabric.Vpc(fabric.Meta{Name: unique(t, "foreign")}, fabric.VpcSpec{EnableExternal: true, ExtraExternalSubnets: []string{"x"}, Dynamic: &fabric.DynamicRouting{VrfID: 60001, ExternalSubnet: "x", Redistribute: []string{"nat"}}})
	if err := c.Create(context.Background(), foreign); err != nil {
		t.Fatal(err)
	}
	network := pinnedNetwork(t, c, unique(t, "pin"), 60001)
	reconcileNetwork(t, c, network.Name)
	requireCondition(t, getNetwork(t, c, network.Name).Status.Conditions, commonv1.ConditionReady, metav1.ConditionFalse, ReasonVRFInUse)
	requireNoVpc(t, c, network.Name)
}

func TestNetworkReconcilerRefusesAPinnedVrfIDOfARedistributedHostTable(t *testing.T) {
	c := cleanEnv(t)
	bgpSettings(t)
	setSetting(t, "network.bgp.redistribute-tables", "7,198")
	network := pinnedNetwork(t, c, unique(t, "pin"), 198)
	reconcileNetwork(t, c, network.Name)
	got := getNetwork(t, c, network.Name)
	requireCondition(t, got.Status.Conditions, commonv1.ConditionReady, metav1.ConditionFalse, ReasonVRFReserved)
	if message := meta.FindStatusCondition(got.Status.Conditions, commonv1.ConditionReady).Message; !strings.Contains(message, "redistributed host table") {
		t.Fatalf("message %q", message)
	}
	requireNoVpc(t, c, network.Name)

	setSetting(t, "network.bgp.redistribute-tables", "7")
	reconcileNetwork(t, c, network.Name)
	requireCondition(t, getNetwork(t, c, network.Name).Status.Conditions, commonv1.ConditionReady, metav1.ConditionFalse, ReasonVpcPending)
	if got := vrfOf(t, c, network.Name); got != 198 {
		t.Fatalf("id %d", got)
	}
}

func TestNetworkReconcilerKeepsAProvisionedNetworkWithARedistributedVrfID(t *testing.T) {
	c := cleanEnv(t)
	bgpSettings(t)
	network := pinnedNetwork(t, c, unique(t, "pin"), 198)
	reconcileNetwork(t, c, network.Name)
	if err := fabrictest.MarkVpcStandby(context.Background(), c, network.Name); err != nil {
		t.Fatal(err)
	}
	reconcileNetwork(t, c, network.Name)
	requireCondition(t, getNetwork(t, c, network.Name).Status.Conditions, commonv1.ConditionReady, metav1.ConditionTrue, ReasonVpcReady)

	setSetting(t, "network.bgp.redistribute-tables", "198")
	reconcileNetwork(t, c, network.Name)
	got := getNetwork(t, c, network.Name).Status.Conditions
	requireCondition(t, got, commonv1.ConditionReady, metav1.ConditionTrue, ReasonVpcReady)
	requireCondition(t, got, ConditionVRFPolicy, metav1.ConditionFalse, ReasonVRFReserved)
	if vrfOf(t, c, network.Name) != 198 {
		t.Fatal("the Vpc must keep its id")
	}

	setSetting(t, "network.bgp.redistribute-tables", "7")
	reconcileNetwork(t, c, network.Name)
	if meta.FindStatusCondition(getNetwork(t, c, network.Name).Status.Conditions, ConditionVRFPolicy) != nil {
		t.Fatal("the VRFPolicy condition must go when the Setting no longer lists the id")
	}
}

func TestNetworkReconcilerNamesThePlaneSubnetAfterTheVpcOfADigitNetwork(t *testing.T) {
	c := cleanEnv(t)
	network := networkOf("3"+unique(t, "net"), "acme", "10.100.0.0/16")
	requireAccepted(t, c, network)
	reconcileNetwork(t, c, network.Name)
	vpc := VpcName(network.Name)
	if got := getNetwork(t, c, network.Name).Status.VPC; got != vpc {
		t.Fatalf("status VPC %q, want %q", got, vpc)
	}
	if planeSubnetOf(t, c, vpc).GetName() != LBSubnetName(vpc) {
		t.Fatal("the plane Subnet must be named after the Vpc")
	}
}
