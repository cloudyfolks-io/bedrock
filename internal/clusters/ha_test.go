package clusters

import (
	"context"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	sigyaml "sigs.k8s.io/yaml"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabrictest"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const testVIP = "100.69.0.7"

var testPool = []string{"10.100.0.10", "10.100.0.11", "10.100.0.12"}

func haCluster() computev1.KubernetesCluster {
	cluster := testCluster()
	cluster.Spec.ControlPlane.Replicas = ptr.To(computev1.ControlPlaneReplicasHighlyAvailable)
	return cluster
}

func haInput() ControlPlaneInput {
	return ControlPlaneInput{
		Cluster: haCluster(), Labels: testLabels, Address: testVIP, PodAddresses: testPool, RuntimeClass: "kata",
		NIC: network.NIC{Class: network.NetworkClassManaged, ManagementRoutes: []network.PodRoute{{Destination: "192.0.2.0/24", Gateway: "100.80.0.1"}}},
	}
}

func patchOf(t *testing.T, obj *unstructured.Unstructured, component string) appsv1.StatefulSet {
	t.Helper()
	for _, entry := range nested[[]any](t, obj, "spec", "patches") {
		patch := entry.(map[string]any)
		if patch["target"].(map[string]any)["component"] != component {
			continue
		}
		var sts appsv1.StatefulSet
		if err := sigyaml.Unmarshal([]byte(patch["patch"].(map[string]any)["content"].(string)), &sts); err != nil {
			t.Fatal(err)
		}
		return sts
	}
	t.Fatalf("no patch for the component %s", component)
	return appsv1.StatefulSet{}
}

func TestRenderHighlyAvailableControlPlaneUsesEtcdAndTheAPIAddress(t *testing.T) {
	obj, err := RenderControlPlane(haInput())
	if err != nil {
		t.Fatal(err)
	}
	if got := nested[int64](t, obj, "spec", "replicas"); got != 3 {
		t.Fatalf("replicas %d", got)
	}
	if nested[string](t, obj, "spec", "externalAddress") != testVIP {
		t.Fatal("the external address must be the API address")
	}
	etcd := nested[map[string]any](t, obj, "spec", "storage", "etcd")
	if nested[string](t, obj, "spec", "storage", "type") != "etcd" || etcd["image"] != EtcdImage || etcd["autoDeletePVCs"] != true {
		t.Fatalf("storage %v", nested[map[string]any](t, obj, "spec", "storage"))
	}
	if nested[string](t, obj, "spec", "storage", "etcd", "persistence", "storageClass") != DataStorageClass {
		t.Fatal("etcd keeps its data on the block storage class")
	}
	if nested[string](t, obj, "spec", "storage", "etcd", "resources", "requests", "cpu") != EtcdCPURequest {
		t.Fatal("etcd requests are counted by the quota of the project")
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "storage", "kine"); found {
		t.Fatal("no kine with etcd")
	}
	if nested[string](t, obj, "spec", "persistence", "type") != "emptyDir" {
		t.Fatal("the control plane pods keep no state of their own")
	}
	sans := nested[[]any](t, obj, "spec", "k0sConfig", "spec", "api", "sans")
	if !slices.Equal(sans, []any{testVIP, testPool[0], testPool[1], testPool[2]}) {
		t.Fatalf("sans %v", sans)
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "k0sConfig", "spec", "api", "address"); found {
		t.Fatal("three pods cannot advertise one pod address")
	}
}

func TestRenderHighlyAvailableControlPlaneSpreadsBothStatefulSetsApart(t *testing.T) {
	obj, err := RenderControlPlane(haInput())
	if err != nil {
		t.Fatal(err)
	}
	constraints := nested[[]any](t, obj, "spec", "topologySpreadConstraints")
	if len(constraints) != 1 {
		t.Fatalf("constraints %v", constraints)
	}
	raw, _ := sigyaml.Marshal(constraints[0])
	var constraint corev1.TopologySpreadConstraint
	if err := sigyaml.Unmarshal(raw, &constraint); err != nil {
		t.Fatal(err)
	}
	if constraint.MaxSkew != 1 || constraint.TopologyKey != "kubernetes.io/hostname" || constraint.WhenUnsatisfiable != corev1.DoNotSchedule {
		t.Fatalf("constraint %+v", constraint)
	}
	if constraint.LabelSelector.MatchLabels["cluster"] != "prod" || constraint.LabelSelector.MatchLabels["app"] != "k0smotron" || !slices.Equal(constraint.MatchLabelKeys, []string{"component"}) {
		t.Fatalf("the control plane pods and the etcd pods spread apart: %+v", constraint)
	}
}

func TestRenderHighlyAvailablePatchesAttachBothStatefulSets(t *testing.T) {
	obj, err := RenderControlPlane(haInput())
	if err != nil {
		t.Fatal(err)
	}
	prefix := "vpc.kube-system.fabric.cloudyfolks.io/"
	control := patchOf(t, obj, ControlPlane)
	annotations := control.Spec.Template.Annotations
	if annotations[prefix+"ip_pool"] != strings.Join(testPool, ",") || annotations[prefix+"ip_address"] != "" {
		t.Fatalf("control plane annotations %v", annotations)
	}
	etcd := patchOf(t, obj, EtcdComponent)
	annotations = etcd.Spec.Template.Annotations
	if annotations[prefix+"ip_pool"] != "" || annotations[prefix+"ip_address"] != "" {
		t.Fatalf("Fabric picks the etcd addresses: %v", annotations)
	}
	if annotations["fabric.cloudyfolks.io/logical_switch"] != network.TenantManagedSubnet || annotations[prefix+"logical_switch"] != network.FabricName(testNamespace, "default") {
		t.Fatalf("etcd needs eth0 on the managed subnet and net1 on the project subnet: %v", annotations)
	}
	for _, sts := range []appsv1.StatefulSet{control, etcd} {
		if ptr.Deref(sts.Spec.Template.Spec.RuntimeClassName, "") != "kata" || sts.Spec.Template.Labels[network.NetworkClassLabel] != network.NetworkClassManaged {
			t.Fatalf("template %+v", sts.Spec.Template)
		}
	}
}

func TestRenderSingleControlPlaneStaysOnKine(t *testing.T) {
	cluster := testCluster()
	cluster.Spec.ControlPlane.Replicas = ptr.To(computev1.ControlPlaneReplicasSingle)
	obj, err := RenderControlPlane(ControlPlaneInput{Cluster: cluster, Labels: testLabels, Address: "10.100.0.10"})
	if err != nil {
		t.Fatal(err)
	}
	if nested[int64](t, obj, "spec", "replicas") != 1 || nested[string](t, obj, "spec", "storage", "type") != "kine" || len(nested[[]any](t, obj, "spec", "patches")) != 1 {
		t.Fatalf("spec %v", obj.Object["spec"])
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "topologySpreadConstraints"); found {
		t.Fatal("one replica has no spread")
	}
	if RenderBudgets(cluster, testLabels) != nil {
		t.Fatal("one replica has no disruption budget")
	}
}

func TestRenderBudgetsKeepTwoOfThreeOfEachStatefulSet(t *testing.T) {
	budgets := RenderBudgets(haCluster(), testLabels)
	if len(budgets) != 2 {
		t.Fatalf("budgets %v", budgets)
	}
	for index, component := range []string{"cluster", "etcd"} {
		budget := budgets[index]
		if budget.Spec.MinAvailable.IntValue() != 2 || budget.Spec.Selector.MatchLabels["component"] != component || budget.Spec.Selector.MatchLabels["cluster"] != "prod" {
			t.Fatalf("budget %+v", budget)
		}
		if len(budget.OwnerReferences) != 1 || budget.OwnerReferences[0].Name != "prod" {
			t.Fatalf("owners %+v", budget.OwnerReferences)
		}
	}
	if budgets[0].Name != "kmc-prod" || budgets[1].Name != "kmc-prod-etcd" {
		t.Fatalf("names %s %s", budgets[0].Name, budgets[1].Name)
	}
}

func TestRequestsCountThreeControlPlanePodsAndEtcd(t *testing.T) {
	ha := Requests(3)
	for name, want := range map[corev1.ResourceName]string{corev1.ResourceRequestsCPU: "2250m", corev1.ResourceRequestsMemory: "4608Mi", corev1.ResourceRequestsStorage: "15Gi"} {
		got := ha[name]
		if got.Cmp(resource.MustParse(want)) != 0 {
			t.Errorf("%s = %s, want %s", name, got.String(), want)
		}
	}
	single := Requests(1)
	cpu, memory := single[corev1.ResourceRequestsCPU], single[corev1.ResourceRequestsMemory]
	if cpu.Cmp(resource.MustParse("500m")) != 0 || memory.Cmp(resource.MustParse("1Gi")) != 0 {
		t.Fatalf("single %v", single)
	}
}

func TestRenderAPIAddressBalancesThePortsOverThePods(t *testing.T) {
	cluster := haCluster()
	in := APIAddressInput{Cluster: cluster, Labels: testLabels, VPC: "acme", Address: testVIP, PodAddresses: testPool}
	vip := RenderAPIVip(in)
	if nested[string](t, vip, "spec", "subnet") != network.LBSubnetName("acme") || nested[string](t, vip, "spec", "v4ip") != testVIP {
		t.Fatalf("vip %v", vip.Object)
	}
	if _, uid, ok := network.OwnerOf(vip); !ok || uid != cluster.UID || vip.GetLabels()[network.LabelManaged] != "true" {
		t.Fatalf("the sweeper must find the owner: %v %v", vip.GetLabels(), vip.GetAnnotations())
	}
	rules := RenderAPIRules(in)
	if len(rules) != 3 {
		t.Fatalf("rules %d", len(rules))
	}
	names := APIObjectNames(cluster)
	for index, port := range []int64{6443, 8132, 9443} {
		rule := rules[index]
		ports := nested[[]any](t, rule, "spec", "ports")
		endpoints := nested[[]any](t, rule, "spec", "endpoints")
		if nested[string](t, rule, "spec", "vip") != testVIP || ports[0].(map[string]any)["port"] != port || len(endpoints) != 3 {
			t.Fatalf("rule %v", rule.Object)
		}
		if rule.GetAnnotations()["fabric.cloudyfolks.io/service_health_check"] != "true" {
			t.Fatalf("a lost pod must leave the rotation: %v", rule.GetAnnotations())
		}
		if names[rule.GetName()] != fabric.SwitchLBRuleGVK.Kind {
			t.Fatalf("the delete misses %s", rule.GetName())
		}
	}
	if names[vip.GetName()] != fabric.VipGVK.Kind || len(names) != 4 {
		t.Fatalf("names %v", names)
	}
	in.Address = ""
	if _, found, _ := unstructured.NestedFieldNoCopy(RenderAPIVip(in).Object, "spec", "v4ip"); found {
		t.Fatal("Fabric picks the first address")
	}
}

func TestTheEtcdImageIsInTheOfflineBundle(t *testing.T) {
	cfg, err := release.LoadBuildConfig(filepath.Join("..", "..", "release", "components.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	versions := 0
	for _, component := range cfg.Components {
		if component.Name != "clusters" {
			continue
		}
		for _, version := range component.Versions {
			versions++
			if !slices.ContainsFunc(version.Parts, func(part release.ComponentConfig) bool { return slices.Contains(part.ExtraImages, EtcdImage) }) {
				t.Errorf("release/components.yaml must list %s as an extra image of clusters %s", EtcdImage, version.Version)
			}
		}
	}
	if versions == 0 {
		t.Fatal("release/components.yaml has no clusters version")
	}
}

func TestValidateClusterRefusesAPinnedAddressWithThreeReplicas(t *testing.T) {
	cluster := haCluster()
	cluster.Spec.ControlPlane.Address = "10.100.0.20"
	issues := ValidateCluster(cluster)
	if len(issues) != 1 || issues[0].Field != "spec.controlPlane.address" {
		t.Fatalf("issues %v", issues)
	}
	cluster.Spec.ControlPlane.Address = ""
	cluster.Spec.ControlPlane.Replicas = ptr.To(int32(2))
	if issues := ValidateCluster(cluster); len(issues) != 1 || issues[0].Field != "spec.controlPlane.replicas" {
		t.Fatalf("issues %v", issues)
	}
}

func TestClusterOfPodMapsTheEtcdPods(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: fixtureNamespace, Name: "kmc-prod-etcd-1", Labels: map[string]string{"app": "k0smotron", "cluster": "prod", "component": "etcd"},
		OwnerReferences: []metav1.OwnerReference{{Kind: "StatefulSet", Name: "kmc-prod-etcd", Controller: ptr.To(true)}},
	}}
	if requests := clusterOfPod(context.Background(), pod); len(requests) != 1 || requests[0].Name != "prod" {
		t.Fatalf("requests %v", requests)
	}
}

func TestAnotherClustersPodAddressesAreTaken(t *testing.T) {
	other := haCluster()
	other.Name = "other"
	other.Status.ControlPlane = computev1.KubernetesControlPlaneStatus{Address: testVIP, PodAddresses: testPool}
	taken := takenAddresses(nil, []computev1.KubernetesCluster{other}, testCluster())
	for _, address := range testPool {
		if !slices.Contains(taken, netipOf(t, address)) {
			t.Fatalf("taken %v", taken)
		}
	}
}

func haObjects(hosts int, tenantManagement bool) []client.Object {
	objects := []client.Object{
		&platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName}, Spec: platformv1.ClusterSpec{ManagementCIDR: "192.0.2.0/24"}},
		&platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: ReplicasSetting}, Spec: platformv1.SettingSpec{Value: "3"}},
		fabricPlane(fixtureNetwork),
	}
	if tenantManagement {
		objects = append(objects, &platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: "network.tenant-management.enabled"}, Spec: platformv1.SettingSpec{Value: "true"}})
	}
	for index := range hosts {
		objects = append(objects, &platformv1.Host{
			ObjectMeta: metav1.ObjectMeta{Name: "host-" + string(rune('a'+index))},
			Spec:       platformv1.HostSpec{Roles: []string{platformv1.RoleControlPlane, platformv1.RoleWorkload}},
		})
	}
	objects = append(objects, &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "storage"}, Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleCephOSD}}})
	return objects
}

func fabricPlane(vpc string) *unstructured.Unstructured {
	plane := &unstructured.Unstructured{}
	plane.SetGroupVersionKind(fabric.SubnetGVK)
	plane.SetName(network.LBSubnetName(vpc))
	return plane
}

func (h *harness) vip(cluster string) (*unstructured.Unstructured, bool) {
	h.t.Helper()
	obj, found, err := fabricObject(context.Background(), h.client, fabric.VipGVK, network.InternalVipName(fixtureNamespace, APIName(cluster)))
	if err != nil {
		h.t.Fatal(err)
	}
	return obj, found
}

// provisionHA runs a cluster that takes its replicas from the Setting up to
// the applied control plane.
func provisionHA(t *testing.T, h *harness, name string) {
	t.Helper()
	h.create(testCluster2(name))
	h.reconcile(name)
	if replicas := h.cluster(name).Spec.ControlPlane.Replicas; replicas == nil || *replicas != 3 {
		t.Fatalf("the Setting gives 3 replicas: %v", replicas)
	}
	if _, reason := h.readyReason(name); reason != ReasonAPIAddressPending {
		t.Fatalf("reason %s", reason)
	}
	if _, found := h.k0smotronCluster(name); found {
		t.Fatal("no control plane before the API address exists")
	}
	vip, found := h.vip(name)
	if !found {
		t.Fatal("no Vip")
	}
	if err := fabrictest.MarkVipAllocated(context.Background(), h.client, vip.GetName(), testVIP); err != nil {
		t.Fatal(err)
	}
	h.reconcile(name)
}

func TestReconcileHighlyAvailableRecordsThePodsThenTheVipThenAppliesTheControlPlane(t *testing.T) {
	h := newHarness(t, haObjects(3, true)...)
	provisionHA(t, h, "prod")
	status := h.cluster("prod").Status
	if status.ControlPlane.Address != testVIP || !slices.Equal(status.ControlPlane.PodAddresses, testPool) || status.Endpoint != "https://"+testVIP+":6443" {
		t.Fatalf("status %+v", status)
	}
	obj, found := h.k0smotronCluster("prod")
	if !found || nested[string](t, obj, "spec", "externalAddress") != testVIP || nested[int64](t, obj, "spec", "replicas") != 3 {
		t.Fatalf("control plane %v", obj)
	}
	for name, kind := range APIObjectNames(h.cluster("prod")) {
		gvk := fabric.VipGVK
		if kind == fabric.SwitchLBRuleGVK.Kind {
			gvk = fabric.SwitchLBRuleGVK
		}
		obj, found, err := fabricObject(context.Background(), h.client, gvk, name)
		if err != nil || !found {
			t.Fatalf("%s %s: %v", kind, name, err)
		}
		if kind == fabric.SwitchLBRuleGVK.Kind && nested[string](t, obj, "spec", "vip") != testVIP {
			t.Fatalf("rule %v", obj.Object)
		}
	}
	for _, name := range []string{"kmc-prod", "kmc-prod-etcd"} {
		var budget policyv1.PodDisruptionBudget
		if err := h.client.Get(context.Background(), client.ObjectKey{Namespace: fixtureNamespace, Name: name}, &budget); err != nil {
			t.Fatalf("budget %s: %v", name, err)
		}
	}
}

func TestTheSettingDoesNotChangeAnExistingControlPlane(t *testing.T) {
	h := newHarness(t, haObjects(3, true)...)
	h.create(testCluster2("old"))
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(clusterGVK)
	existing.SetNamespace(fixtureNamespace)
	existing.SetName("old")
	_ = unstructured.SetNestedField(existing.Object, int64(1), "spec", "replicas")
	h.create(existing)
	h.reconcile("old")
	if replicas := h.cluster("old").Spec.ControlPlane.Replicas; replicas == nil || *replicas != 1 {
		t.Fatalf("a control plane of an older release keeps 1 replica: %v", replicas)
	}
}

func TestTheSettingDoesNotOverrideAPinnedAddress(t *testing.T) {
	h := newHarness(t, haObjects(3, true)...)
	cluster := testCluster2("pinned")
	cluster.Spec.ControlPlane.Address = "10.100.0.20"
	h.create(cluster)
	h.reconcile("pinned")
	if replicas := h.cluster("pinned").Spec.ControlPlane.Replicas; replicas != nil {
		t.Fatalf("replicas %v", *replicas)
	}
	if _, reason := h.readyReason("pinned"); reason != ReasonInvalidSpec {
		t.Fatalf("reason %s", reason)
	}
}

func TestHighlyAvailableNeedsThreeWorkloadHostsAndTenantManagement(t *testing.T) {
	for _, tc := range []struct {
		name             string
		hosts            int
		tenantManagement bool
		reason           string
	}{
		{"two hosts", 2, true, ReasonNotEnoughHosts},
		{"no tenant management", 3, false, ReasonTenantManagementRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, haObjects(tc.hosts, tc.tenantManagement)...)
			h.create(testCluster2("prod"))
			h.reconcile("prod")
			if _, reason := h.readyReason("prod"); reason != tc.reason {
				t.Fatalf("reason %s", reason)
			}
			if _, found := h.vip("prod"); found {
				t.Fatal("a refused cluster makes no Vip")
			}
			if pool := h.cluster("prod").Status.ControlPlane.PodAddresses; len(pool) > 0 {
				t.Fatalf("a refused cluster records no address: %v", pool)
			}
		})
	}
}

func TestAForeignVipIsAConflict(t *testing.T) {
	foreign := &unstructured.Unstructured{}
	foreign.SetGroupVersionKind(fabric.VipGVK)
	foreign.SetName(network.InternalVipName(fixtureNamespace, APIName("prod")))
	foreign.SetAnnotations(map[string]string{network.AnnotationOwnerName: "lb", network.AnnotationOwnerUID: "someone"})
	h := newHarness(t, append(haObjects(3, true), foreign)...)
	h.create(testCluster2("prod"))
	h.reconcile("prod")
	if _, reason := h.readyReason("prod"); reason != ReasonNameConflict {
		t.Fatalf("reason %s", reason)
	}
}

// makeHAPods makes the StatefulSets of the control plane and etcd, and
// marks the given ordinals ready.
func (h *harness) makeHAPods(name string, control, etcd []int) {
	h.t.Helper()
	ctx := context.Background()
	obj, found := h.k0smotronCluster(name)
	if !found {
		h.t.Fatal("no control plane")
	}
	obj.SetUID(types.UID("uid-k0s-" + name))
	_ = unstructured.SetNestedField(obj.Object, int64(len(control)), "status", "readyReplicas")
	if err := h.client.Update(ctx, obj); err != nil {
		h.t.Fatal(err)
	}
	k0sOwner := []metav1.OwnerReference{{APIVersion: "k0smotron.io/v1beta2", Kind: "Cluster", Name: name, UID: obj.GetUID(), Controller: ptr.To(true)}}
	for set, ready := range map[string][]int{StatefulSetName(name): control, EtcdStatefulSetName(name): etcd} {
		sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: fixtureNamespace, Name: set, UID: types.UID("uid-" + set), OwnerReferences: k0sOwner}}
		if err := h.client.Create(ctx, sts); client.IgnoreAlreadyExists(err) != nil {
			h.t.Fatal(err)
		}
		for ordinal := range 3 {
			status := corev1.ConditionFalse
			if slices.Contains(ready, ordinal) {
				status = corev1.ConditionTrue
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: fixtureNamespace, Name: set + "-" + string(rune('0'+ordinal)), OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: set, UID: sts.UID, Controller: ptr.To(true)}}},
				Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}},
			}
			if err := h.client.Create(ctx, pod); client.IgnoreAlreadyExists(err) != nil {
				h.t.Fatal(err)
			}
		}
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: fixtureNamespace, Name: KubeconfigSecretName(name), OwnerReferences: k0sOwner}, Data: map[string][]byte{"value": []byte("kubeconfig")}}
	if err := h.client.Create(ctx, secret); client.IgnoreAlreadyExists(err) != nil {
		h.t.Fatal(err)
	}
}

func TestAHighlyAvailableControlPlaneIsReadyWithAQuorum(t *testing.T) {
	for _, tc := range []struct {
		name          string
		control, etcd []int
		ready         bool
	}{
		{"all", []int{0, 1, 2}, []int{0, 1, 2}, true},
		{"one control plane pod lost", []int{1, 2}, []int{0, 1, 2}, true},
		{"one etcd member lost", []int{0, 1, 2}, []int{0, 2}, true},
		{"two control plane pods lost", []int{2}, []int{0, 1, 2}, false},
		{"etcd without quorum", []int{0, 1, 2}, []int{1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, haObjects(3, true)...)
			cluster := testCluster2("prod")
			cluster.Spec.Workers = nil
			h.create(cluster)
			h.reconcile("prod")
			vip, _ := h.vip("prod")
			if err := fabrictest.MarkVipAllocated(context.Background(), h.client, vip.GetName(), testVIP); err != nil {
				t.Fatal(err)
			}
			h.reconcile("prod")
			h.makeHAPods("prod", tc.control, tc.etcd)
			h.reconcile("prod")
			status := h.cluster("prod").Status
			if status.ControlPlane.Ready != tc.ready || status.ControlPlane.ReadyReplicas != int32(len(tc.control)) {
				t.Fatalf("status %+v", status.ControlPlane)
			}
			if tc.ready != (status.Phase == computev1.KubernetesClusterPhaseReady) {
				t.Fatalf("phase %s", status.Phase)
			}
		})
	}
}

func TestDeleteHighlyAvailableWaitsForEtcdThenRemovesTheAPIAddress(t *testing.T) {
	h := newHarness(t, haObjects(3, true)...)
	cluster := testCluster2("prod")
	cluster.Spec.Workers = nil
	h.create(cluster)
	h.reconcile("prod")
	vip, _ := h.vip("prod")
	if err := fabrictest.MarkVipAllocated(context.Background(), h.client, vip.GetName(), testVIP); err != nil {
		t.Fatal(err)
	}
	h.reconcile("prod")
	ctx := context.Background()
	etcd := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: fixtureNamespace, Name: EtcdStatefulSetName("prod")}}
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: fixtureNamespace, Name: "etcd-data-kmc-prod-etcd-2"}}
	for _, obj := range []client.Object{etcd, claim} {
		if err := h.client.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	h.deleteCluster("prod")
	h.reconcile("prod")
	h.reconcile("prod")
	if _, found := h.k0smotronCluster("prod"); found {
		t.Fatal("the control plane goes first")
	}
	if _, found := h.vip("prod"); !found {
		t.Fatal("the API address stays while etcd runs")
	}
	if err := h.client.Delete(ctx, etcd); err != nil {
		t.Fatal(err)
	}
	h.reconcile("prod")
	if _, found := h.vip("prod"); !found {
		t.Fatal("the API address stays while an etcd claim exists")
	}
	if err := h.client.Delete(ctx, claim); err != nil {
		t.Fatal(err)
	}
	h.reconcile("prod")
	if _, found := h.vip("prod"); found {
		t.Fatal("the Vip must go")
	}
	for name, kind := range APIObjectNames(h.cluster("prod")) {
		if kind == fabric.SwitchLBRuleGVK.Kind {
			if _, found, _ := fabricObject(ctx, h.client, fabric.SwitchLBRuleGVK, name); found {
				t.Fatalf("the rule %s must go", name)
			}
		}
	}
	h.reconcile("prod")
	if h.clusterExists("prod") {
		t.Fatal("the finalizer must be released")
	}
}

func netipOf(t *testing.T, address string) netip.Addr {
	t.Helper()
	addr, err := netip.ParseAddr(address)
	if err != nil {
		t.Fatal(err)
	}
	return addr
}

// The Fabric check of an endpoint runs on the host of the pod, so it never
// fails while that host is down: the rules keep only the ready pods.
func TestTheAPIRulesLeaveOutThePodsThatAreNotReady(t *testing.T) {
	h := newHarness(t, haObjects(3, true)...)
	provisionHA(t, h, "prod")
	endpoints := func() []string {
		t.Helper()
		h.reconcile("prod")
		var all [][]string
		for name, kind := range APIObjectNames(h.cluster("prod")) {
			if kind != fabric.SwitchLBRuleGVK.Kind {
				continue
			}
			obj, found, err := fabricObject(context.Background(), h.client, fabric.SwitchLBRuleGVK, name)
			if err != nil || !found {
				t.Fatalf("rule %s: %v", name, err)
			}
			got, _, _ := unstructured.NestedStringSlice(obj.Object, "spec", "endpoints")
			all = append(all, got)
		}
		for _, got := range all[1:] {
			if !slices.Equal(got, all[0]) {
				t.Fatalf("the rules differ: %v", all)
			}
		}
		return all[0]
	}
	if got := endpoints(); !slices.Equal(got, testPool) {
		t.Fatalf("before the pods exist: %v", got)
	}
	h.makeHAPods("prod", []int{0, 1}, []int{0, 1, 2})
	setReady := func(ordinal int, ready corev1.ConditionStatus) {
		t.Helper()
		var pod corev1.Pod
		if err := h.client.Get(context.Background(), client.ObjectKey{Namespace: fixtureNamespace, Name: ControlPlanePodNameAt("prod", int32(ordinal))}, &pod); err != nil {
			t.Fatal(err)
		}
		pod.Annotations = map[string]string{"fabric.cloudyfolks.io/ip_address": "100.80.0.9", "vpc.kube-system.fabric.cloudyfolks.io/ip_address": testPool[ordinal]}
		if err := h.client.Update(context.Background(), &pod); err != nil {
			t.Fatal(err)
		}
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: ready}}
		if err := h.client.Status().Update(context.Background(), &pod); err != nil {
			t.Fatal(err)
		}
	}
	setReady(0, corev1.ConditionTrue)
	setReady(1, corev1.ConditionTrue)
	setReady(2, corev1.ConditionFalse)
	if got := endpoints(); !slices.Equal(got, testPool[:2]) {
		t.Fatalf("pod 2 is not ready: %v", got)
	}
	setReady(2, corev1.ConditionTrue)
	if got := endpoints(); !slices.Equal(got, testPool) {
		t.Fatalf("all pods are ready: %v", got)
	}
	for ordinal := range 3 {
		setReady(ordinal, corev1.ConditionFalse)
	}
	if got := endpoints(); !slices.Equal(got, testPool) {
		t.Fatalf("no pod is ready: %v", got)
	}
}
