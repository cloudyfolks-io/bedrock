package network

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
)

const fabricSubnetPolicy = "../../manifests/90-bedrock/network-fabric-subnet-policy.yaml"

func fabricSubnetObject(name, cidr string, managed bool) *unstructured.Unstructured {
	subnet := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"protocol": "IPv4", "cidrBlock": cidr, "gateway": strings.TrimSuffix(cidr, "0/16") + "1"}}}
	subnet.SetGroupVersionKind(fabric.SubnetGVK)
	subnet.SetName(name)
	if managed {
		subnet.SetLabels(map[string]string{LabelManaged: "true"})
	}
	return subnet
}

// changeFabricSubnet changes a live Fabric Subnet with the client (dry run)
// and returns the error of the API server.
func changeFabricSubnet(t *testing.T, c client.Client, admin client.Client, name string, change func(*unstructured.Unstructured)) error {
	t.Helper()
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(fabric.SubnetGVK)
	if err := admin.Get(context.Background(), client.ObjectKey{Name: name}, live); err != nil {
		t.Fatal(err)
	}
	change(live)
	return c.Update(context.Background(), live, client.DryRunAll)
}

func setCIDR(cidr string) func(*unstructured.Unstructured) {
	return func(subnet *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(subnet.Object, cidr, "spec", "cidrBlock")
	}
}

func TestFabricSubnetPolicyKeepsTheCIDRsOfBedrock(t *testing.T) {
	admin, cfg := testEnv(t)
	ctx := context.Background()
	pod, join, tenant, foreign := "ovn-default", "join", unique(t, "acme-web-default-"), unique(t, "foreign-")
	for _, subnet := range []*unstructured.Unstructured{
		fabricSubnetObject(pod, "10.16.0.0/16", false),
		fabricSubnetObject(join, "100.64.0.0/16", false),
		fabricSubnetObject(tenant, "10.100.0.0/16", true),
		fabricSubnetObject(foreign, "10.101.0.0/16", false),
	} {
		if err := admin.Create(ctx, subnet); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = admin.Delete(ctx, subnet) })
	}
	installPolicy(t, admin, fabricSubnetPolicy, func() bool {
		return changeFabricSubnet(t, admin, admin, tenant, setCIDR("10.102.0.0/16")) != nil
	})
	fabricController := impersonating(t, cfg, "system:serviceaccount:kube-system:fabric-controller", "system:masters")
	operator := impersonating(t, cfg, "system:serviceaccount:bedrock-system:bedrock-operator", "system:masters")

	for _, name := range []string{pod, join, tenant} {
		for user, c := range map[string]client.Client{"cluster admin": admin, "Fabric controller": fabricController} {
			err := changeFabricSubnet(t, c, admin, name, setCIDR("10.110.0.0/16"))
			if err == nil || !strings.Contains(err.Error(), "cannot change") {
				t.Errorf("%s changed the cidrBlock of %s: %v", user, name, err)
			}
		}
		// The Fabric controllers keep writing the rest of the Subnet and its status.
		if err := changeFabricSubnet(t, fabricController, admin, name, func(subnet *unstructured.Unstructured) {
			subnet.SetAnnotations(map[string]string{"ovn.fabric.cloudyfolks.io/logical_router": "ovn-cluster"})
			_ = unstructured.SetNestedStringSlice(subnet.Object, []string{"10.110.0.9"}, "spec", "excludeIps")
		}); err != nil {
			t.Errorf("an update of %s that keeps its cidrBlock: %v", name, err)
		}
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(fabric.SubnetGVK)
		if err := admin.Get(ctx, client.ObjectKey{Name: name}, live); err != nil {
			t.Fatal(err)
		}
		_ = unstructured.SetNestedField(live.Object, int64(1), "status", "v4usingIPs")
		if err := fabricController.Status().Update(ctx, live, client.DryRunAll); err != nil {
			t.Errorf("a status update of %s: %v", name, err)
		}
	}
	if err := changeFabricSubnet(t, admin, admin, foreign, setCIDR("10.111.0.0/16")); err != nil {
		t.Errorf("a Subnet that Bedrock does not own must stay free: %v", err)
	}
	if err := changeFabricSubnet(t, admin, admin, tenant, func(subnet *unstructured.Unstructured) { subnet.SetLabels(nil) }); err == nil || !strings.Contains(err.Error(), "label") {
		t.Errorf("the managed label must stay: %v", err)
	}
	// The Bedrock operator writes its managed Subnets, never the Cluster ones.
	if err := changeFabricSubnet(t, operator, admin, tenant, setCIDR("10.112.0.0/16")); err != nil {
		t.Errorf("the operator writes its own Subnet: %v", err)
	}
	if err := changeFabricSubnet(t, operator, admin, pod, setCIDR("10.17.0.0/16")); err == nil {
		t.Error("the operator must not change the pod network of the Cluster")
	}
}
