package operator

import (
	"context"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

func hostWithRoles(name string, roles ...string) platformv1.Host {
	return platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: platformv1.HostSpec{Roles: roles}}
}

func readyNode(name, arch string) corev1.Node {
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	node.Status.NodeInfo.Architecture = arch
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	return node
}

func vmi(name string, migratable bool) unstructured.Unstructured {
	status := "False"
	if migratable {
		status = "True"
	}
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachineInstance",
		"metadata": map[string]any{"name": name, "namespace": "tenant-a"},
		"status":   map[string]any{"conditions": []any{map[string]any{"type": "LiveMigratable", "status": status, "reason": "DisksNotLiveMigratable"}}},
	}}
}

func vm(name string, annotations map[string]any) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachine",
		"metadata": map[string]any{"name": name, "namespace": "tenant-a", "annotations": annotations},
	}}
}

func renewLease(t *testing.T, ctx context.Context, c client.Client, name string, at time.Time) {
	t.Helper()
	lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: corev1.NamespaceNodeLease}}
	if _, err := controllerutil.CreateOrUpdate(ctx, c, lease, func() error {
		lease.Spec.HolderIdentity = &name
		lease.Spec.RenewTime = &metav1.MicroTime{Time: at}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func createNodeWithStatus(t *testing.T, ctx context.Context, c client.Client, node corev1.Node) {
	t.Helper()
	status := node.Status
	if err := c.Create(ctx, &node); err != nil {
		t.Fatal(err)
	}
	node.Status = status
	if err := c.Status().Update(ctx, &node); err != nil {
		t.Fatal(err)
	}
	renewLease(t, ctx, c, node.Name, time.Now())
}

func TestLiveMigratableReadsTheCondition(t *testing.T) {
	if ok, _ := liveMigratable(vmi("a", true)); !ok {
		t.Fatal("a VMI with LiveMigratable=True migrates")
	}
	if ok, reason := liveMigratable(vmi("a", false)); ok || reason != "DisksNotLiveMigratable" {
		t.Fatalf("migratable %v, reason %q", ok, reason)
	}
	if ok, reason := liveMigratable(unstructured.Unstructured{Object: map[string]any{}}); ok || reason != "no LiveMigratable condition" {
		t.Fatalf("migratable %v, reason %q", ok, reason)
	}
}

func TestAllowsShutdownNeedsTheAnnotationOnTheVM(t *testing.T) {
	vms := []unstructured.Unstructured{vm("a", map[string]any{allowShutdownAnnotation: "true"}), vm("b", map[string]any{allowShutdownAnnotation: "false"})}
	if !allowsShutdown(vms, "tenant-a", "a") || allowsShutdown(vms, "tenant-a", "b") || allowsShutdown(vms, "tenant-a", "c") {
		t.Fatal("only the annotation true on the named VM allows a shutdown")
	}
}

func TestEtcdProblem(t *testing.T) {
	member := func(name string, members int32, healthy bool) platformv1.Host {
		host := hostWithRoles(name, platformv1.RoleControlPlane)
		host.Status.Checks = &platformv1.HostChecks{EtcdMembers: members, EtcdHealthy: healthy}
		return host
	}
	worker := hostWithRoles("w-a", platformv1.RoleWorkload)
	cases := map[string]struct {
		hosts []platformv1.Host
		want  string
	}{
		"healthy":          {[]platformv1.Host{member("cp-a", 2, true), member("cp-b", 2, true), worker}, ""},
		"missing member":   {[]platformv1.Host{member("cp-a", 2, true), member("cp-b", 1, true), worker}, "etcd: cp-b reports 1 of 2 members"},
		"unhealthy member": {[]platformv1.Host{member("cp-a", 2, true), member("cp-b", 2, false), worker}, "etcd: cp-b is not healthy"},
		"no checks":        {[]platformv1.Host{hostWithRoles("cp-a", platformv1.RoleControlPlane)}, "etcd: cp-a reports 0 of 1 members"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := etcdProblem(tc.hosts); got != tc.want {
				t.Fatalf("problem %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEtcdGate(t *testing.T) {
	member := func(name string) platformv1.Host {
		host := hostWithRoles(name, platformv1.RoleControlPlane)
		host.Status.Checks = &platformv1.HostChecks{EtcdMembers: 3, EtcdHealthy: true}
		return host
	}
	sick := member("cp-c")
	sick.Status.Checks.EtcdHealthy = false
	node := func(name string, status corev1.ConditionStatus) corev1.Node {
		ready := readyNode(name, "amd64")
		ready.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}}
		return ready
	}
	controllers := []platformv1.Host{member("cp-a"), member("cp-b"), member("cp-c"), hostWithRoles("w-a", platformv1.RoleWorkload)}
	cases := map[string]struct {
		hosts []platformv1.Host
		nodes []corev1.Node
		want  string
	}{
		"every controller Node is Ready":                  {controllers, []corev1.Node{node("cp-a", corev1.ConditionTrue), node("cp-b", corev1.ConditionTrue), node("cp-c", corev1.ConditionTrue)}, ""},
		"a dead peer still reports healthy facts":         {controllers, []corev1.Node{node("cp-a", corev1.ConditionTrue), node("cp-b", corev1.ConditionTrue), node("cp-c", corev1.ConditionUnknown)}, "etcd: the Node of controller cp-c is not Ready"},
		"a peer Node is NotReady":                         {controllers, []corev1.Node{node("cp-a", corev1.ConditionTrue), node("cp-b", corev1.ConditionFalse), node("cp-c", corev1.ConditionTrue)}, "etcd: the Node of controller cp-b is not Ready"},
		"a peer Node has no Ready condition":              {controllers, []corev1.Node{node("cp-a", corev1.ConditionTrue), {ObjectMeta: metav1.ObjectMeta{Name: "cp-b"}}, node("cp-c", corev1.ConditionTrue)}, "etcd: the Node of controller cp-b is not Ready"},
		"a controller without a Node":                     {controllers, []corev1.Node{node("cp-a", corev1.ConditionTrue), node("cp-b", corev1.ConditionTrue)}, ""},
		"a controller without a Node keeps the fact rule": {[]platformv1.Host{member("cp-a"), member("cp-b"), sick}, []corev1.Node{node("cp-a", corev1.ConditionTrue), node("cp-b", corev1.ConditionTrue)}, "etcd: cp-c is not healthy"},
		"a worker Node is NotReady":                       {controllers, []corev1.Node{node("cp-a", corev1.ConditionTrue), node("cp-b", corev1.ConditionTrue), node("cp-c", corev1.ConditionTrue), node("w-a", corev1.ConditionFalse)}, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := etcdGate(tc.hosts, tc.nodes); got != tc.want {
				t.Fatalf("problem %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSchedulable(t *testing.T) {
	node := func(change func(*corev1.Node)) corev1.Node {
		ready := readyNode("node-a", "amd64")
		change(&ready)
		return ready
	}
	taint := func(effect corev1.TaintEffect) func(*corev1.Node) {
		return func(n *corev1.Node) { n.Spec.Taints = []corev1.Taint{{Key: "example.com/busy", Effect: effect}} }
	}
	cases := map[string]struct {
		node corev1.Node
		want bool
	}{
		"plain Node":             {node(func(*corev1.Node) {}), true},
		"cordoned":               {node(func(n *corev1.Node) { n.Spec.Unschedulable = true }), false},
		"NoSchedule taint":       {node(taint(corev1.TaintEffectNoSchedule)), false},
		"NoExecute taint":        {node(taint(corev1.TaintEffectNoExecute)), false},
		"PreferNoSchedule taint": {node(taint(corev1.TaintEffectPreferNoSchedule)), true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := schedulable(tc.node); got != tc.want {
				t.Fatalf("schedulable %v, want %v", got, tc.want)
			}
		})
	}
}
