package addons

import (
	"context"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

type operatorOf struct{ namespace, name, env, version string }

var virtualizationOperators = []operatorOf{
	{"kubevirt", "virt-operator", "KUBEVIRT_VERSION", "v1.9.0"},
	{"cdi", "cdi-operator", "OPERATOR_VERSION", "v1.66.1"},
	{"aaq", "aaq-operator", "OPERATOR_VERSION", "v1.8.0"},
}

func kubevirtVersion(line string, from ...string) platformv1.ReleaseAddonVersion {
	return platformv1.ReleaseAddonVersion{Version: line, From: from}
}

func operatorObjects() []*unstructured.Unstructured {
	var objects []*unstructured.Unstructured
	for _, operator := range virtualizationOperators {
		objects = append(objects, &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": operator.namespace}}})
		deployment := rookDeployment(operator.namespace, operator.name, nil)
		containers, _, _ := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "containers")
		containers[0].(map[string]any)["env"] = []any{map[string]any{"name": operator.env, "value": operator.version}}
		_ = unstructured.SetNestedSlice(deployment.Object, containers, "spec", "template", "spec", "containers")
		objects = append(objects, deployment)
	}
	aaq := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "aaq.kubevirt.io/v1alpha1", "kind": "AAQ", "metadata": map[string]any{"name": "aaq"}, "spec": map[string]any{}}}
	return append(objects, aaq)
}

// virtualizationBundle lists rook-ceph 1.21 and the given versions of kubevirt.
func virtualizationBundle(versions ...platformv1.ReleaseAddonVersion) release.Bundle {
	bundle := rookBundle(false)
	bundle.Spec.Addons = append(bundle.Spec.Addons, platformv1.ReleaseAddon{Name: KubeVirt, Versions: versions})
	bundle.Addons[KubeVirt] = map[string][]*unstructured.Unstructured{}
	for _, version := range versions {
		bundle.Addons[KubeVirt][version.Version] = operatorObjects()
	}
	return bundle
}

func virtualizationCRs() []*unstructured.Unstructured {
	cr := func(apiVersion, kind, namespace, name string) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{}}}
		obj.SetAPIVersion(apiVersion)
		obj.SetKind(kind)
		obj.SetNamespace(namespace)
		obj.SetName(name)
		return obj
	}
	return []*unstructured.Unstructured{
		cr("kubevirt.io/v1", "KubeVirt", "kubevirt", "kubevirt"),
		cr("cdi.kubevirt.io/v1beta1", "CDI", "", "cdi"),
		cr("aaq.kubevirt.io/v1alpha1", "AAQ", "", "aaq"),
	}
}

func kubevirtFixture(t *testing.T, versions ...platformv1.ReleaseAddonVersion) (*Reconciler, client.Client) {
	t.Helper()
	r, c := rookFixture(t, false)
	r.Bundle = virtualizationBundle(versions...)
	t.Cleanup(func() { removeVirtualization(t, c) })
	return r, c
}

func removeVirtualization(t *testing.T, c client.Client) {
	t.Helper()
	ctx := context.Background()
	objects := append(virtualizationCRs(), &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"namespace": "bedrock-system", "name": inventoryName(KubeVirt)}}})
	for _, operator := range virtualizationOperators {
		objects = append(objects, rookDeployment(operator.namespace, operator.name, nil))
	}
	for _, obj := range objects {
		if err := c.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
			t.Error(err)
		}
	}
}

func operatorsReady(t *testing.T, c client.Client) {
	t.Helper()
	ctx := context.Background()
	for _, operator := range virtualizationOperators {
		var live appsv1.Deployment
		if err := c.Get(ctx, client.ObjectKey{Namespace: operator.namespace, Name: operator.name}, &live); err != nil {
			t.Fatal(err)
		}
		replicas := int32(1)
		if live.Spec.Replicas != nil {
			replicas = *live.Spec.Replicas
		}
		live.Status = appsv1.DeploymentStatus{ObservedGeneration: live.Generation, Replicas: replicas, ReadyReplicas: replicas, UpdatedReplicas: replicas, AvailableReplicas: replicas}
		if err := c.Status().Update(ctx, &live); err != nil {
			t.Fatal(err)
		}
	}
}

// report writes what the operator of the resource would write into its status.
func report(t *testing.T, c client.Client, resource *unstructured.Unstructured, status map[string]any) {
	t.Helper()
	ctx := context.Background()
	if err := c.Create(ctx, resource.DeepCopy()); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	live := resource.DeepCopy()
	if err := c.Get(ctx, client.ObjectKeyFromObject(resource), live); err != nil {
		t.Fatal(err)
	}
	live.Object["status"] = status
	// The test CRD decides whether status is a subresource.
	if err := c.Status().Update(ctx, live); err != nil {
		if err := c.Update(ctx, live); err != nil {
			t.Fatal(err)
		}
	}
}

func available() []any {
	return []any{map[string]any{"type": "Available", "status": "True"}}
}

func reportDeployed(t *testing.T, c client.Client, kubevirt, cdi, aaq string) {
	t.Helper()
	crs := virtualizationCRs()
	report(t, c, crs[0], map[string]any{"phase": "Deployed", "observedKubeVirtVersion": kubevirt, "conditions": available()})
	report(t, c, crs[1], map[string]any{"phase": "Deployed", "observedVersion": cdi})
	report(t, c, crs[2], map[string]any{"phase": "Deployed", "observedVersion": aaq})
}

func installKubeVirt(t *testing.T, r *Reconciler, c client.Client) {
	t.Helper()
	runReconcile(t, r, KubeVirt)
	operatorsReady(t, c)
	reportDeployed(t, c, "v1.9.0", "v1.66.1", "v1.8.0")
	runReconcile(t, r, KubeVirt)
}

func checkKubeVirt(t *testing.T, c client.Client, version, target string) {
	t.Helper()
	status := getAddon(t, c, KubeVirt).Status
	if status.Version != version || status.TargetVersion != target {
		t.Errorf("version %q target %q, want %q and %q", status.Version, status.TargetVersion, version, target)
	}
}

func TestKubeVirtIsARequiredAddonThatGoesAfterRookCeph(t *testing.T) {
	def, ok := Lookup("kubevirt")
	if !ok || !def.Required || !def.BlocksMaintenance || def.EnabledSetting != "" || def.Start == nil || def.Done == nil || len(def.After) != 1 || def.After[0] != Rook {
		t.Fatalf("kubevirt %+v", def)
	}
}

func TestAReleaseWithoutKubeVirtSeedsNoAddonOfIt(t *testing.T) {
	r, c := newFixture(t)
	r.Bundle = rookBundle(false)
	if err := Seed(context.Background(), c, r.Bundle); err != nil {
		t.Fatal(err)
	}
	if exists(c, &platformv1.Addon{}, "", KubeVirt) {
		t.Error("kubevirt was seeded without manifests")
	}
}

func TestKubeVirtIsInstalledOnceAllThreeOperatorsReportItsVersion(t *testing.T) {
	r, c := kubevirtFixture(t, kubevirtVersion("1.9"))
	createAddon(t, c, KubeVirt, true, "")
	runReconcile(t, r, KubeVirt)
	operatorsReady(t, c)
	runReconcile(t, r, KubeVirt)
	checkKubeVirt(t, c, "", "1.9")

	for _, behind := range [][3]string{
		{"v1.8.0", "v1.66.1", "v1.8.0"},
		{"v1.9.0", "v1.65.0", "v1.8.0"},
		{"v1.9.0", "v1.66.1", "v1.7.0"},
	} {
		reportDeployed(t, c, behind[0], behind[1], behind[2])
		runReconcile(t, r, KubeVirt)
		checkKubeVirt(t, c, "", "1.9")
	}

	reportDeployed(t, c, "v1.9.0", "v1.66.1", "v1.8.0")
	report(t, c, virtualizationCRs()[0], map[string]any{"observedKubeVirtVersion": "v1.9.0", "conditions": []any{map[string]any{"type": "Available", "status": "False"}}})
	runReconcile(t, r, KubeVirt)
	checkKubeVirt(t, c, "", "1.9")

	reportDeployed(t, c, "v1.9.0", "v1.66.1", "v1.8.0")
	runReconcile(t, r, KubeVirt)
	checkKubeVirt(t, c, "1.9", "")
}

func outdatedVM(t *testing.T, c client.Client) {
	t.Helper()
	vmi := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"domain": map[string]any{"devices": map[string]any{}}}}}
	vmi.SetAPIVersion("kubevirt.io/v1")
	vmi.SetKind("VirtualMachineInstance")
	vmi.SetNamespace("default")
	vmi.SetName("old-launcher")
	vmi.SetLabels(map[string]string{outdatedLauncherLabel: ""})
	if err := c.Create(context.Background(), vmi); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), vmi) })
}

func setVirtualizationReady(t *testing.T, c client.Client, status metav1.ConditionStatus) {
	t.Helper()
	ctx := context.Background()
	var cluster platformv1.Cluster
	if err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err != nil {
		t.Fatal(err)
	}
	cluster.Status.Conditions = []metav1.Condition{{Type: platformv1.ConditionVirtualizationReady, Status: status, Reason: "Test", Message: "virtualization", LastTransitionTime: metav1.Now()}}
	if err := c.Status().Update(ctx, &cluster); err != nil {
		t.Fatal(err)
	}
}

func TestAnOldLauncherHoldsAChangeOfTheKubeVirtVersionAndNotMaintenance(t *testing.T) {
	r, c := kubevirtFixture(t, kubevirtVersion("1.9"), kubevirtVersion("1.10", "1.9"))
	createAddon(t, c, KubeVirt, true, "")
	setSpecVersion(t, c, KubeVirt, "1.9")
	installKubeVirt(t, r, c)
	checkKubeVirt(t, c, "1.9", "")
	setSpecVersion(t, c, KubeVirt, "1.10")

	setVirtualizationReady(t, c, metav1.ConditionFalse)
	runReconcile(t, r, KubeVirt)
	checkKubeVirt(t, c, "1.9", "")

	setVirtualizationReady(t, c, metav1.ConditionTrue)
	outdatedVM(t, c)
	runReconcile(t, r, KubeVirt)
	checkKubeVirt(t, c, "1.9", "")
	held := condition(t, c, KubeVirt, ConditionVersionCurrent)
	if held.Reason != reasonWaitingForHealth || !strings.Contains(held.Message, "default/old-launcher") {
		t.Errorf("condition %+v", held)
	}
	if blockers := MaintenanceBlockers(Known(), []platformv1.Addon{getAddon(t, c, KubeVirt)}, metav1.Now().Time); len(blockers) != 0 {
		t.Errorf("blockers %v", blockers)
	}
}

// A patch roll has no health check, and an old launcher does not end it either.
func TestAPatchRollOfKubeVirtRunsAndEndsWithAnOldLauncher(t *testing.T) {
	r, c := kubevirtFixture(t, kubevirtVersion("1.9"))
	createAddon(t, c, KubeVirt, true, "")
	installKubeVirt(t, r, c)
	outdatedVM(t, c)
	upgradeBedrock(t, r, c)
	runReconcile(t, r, KubeVirt)
	operatorsReady(t, c)
	runReconcile(t, r, KubeVirt)
	checkKubeVirt(t, c, "1.9", "")
	if release := getAddon(t, c, KubeVirt).Status.ReleaseVersion; release != r.Bundle.Spec.Version {
		t.Errorf("release %q", release)
	}
}

func TestThePatchRollOfKubeVirtWaitsForTheOneOfRookCeph(t *testing.T) {
	r, c := kubevirtFixture(t, kubevirtVersion("1.9"))
	createAddon(t, c, Rook, true, "")
	createAddon(t, c, KubeVirt, true, "")
	installRook(t, r, c)
	installKubeVirt(t, r, c)
	before := getAddon(t, c, KubeVirt).Status.ReleaseVersion
	upgradeBedrock(t, r, c)

	// Rook has not started yet.
	runReconcile(t, r, KubeVirt)
	waiting := condition(t, c, KubeVirt, ConditionVersionCurrent)
	if waiting.Reason != reasonWaitingForAddon || !strings.Contains(waiting.Message, Rook) {
		t.Fatalf("condition %+v", waiting)
	}
	// Rook rolls.
	var operator appsv1.Deployment
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "rook-ceph", Name: "rook-ceph-operator"}, &operator); err != nil {
		t.Fatal(err)
	}
	operator.Status = appsv1.DeploymentStatus{ObservedGeneration: operator.Generation}
	if err := c.Status().Update(context.Background(), &operator); err != nil {
		t.Fatal(err)
	}
	runReconcile(t, r, Rook)
	runReconcile(t, r, KubeVirt)
	if release := getAddon(t, c, KubeVirt).Status.ReleaseVersion; release != before {
		t.Fatalf("kubevirt started while rook-ceph rolls: %q", release)
	}
	markOperatorReady(t, c)
	runReconcile(t, r, Rook)
	runReconcile(t, r, KubeVirt)
	if release := getAddon(t, c, KubeVirt).Status.ReleaseVersion; release != r.Bundle.Spec.Version {
		t.Fatalf("kubevirt did not start: %q", release)
	}
}

// A roll of KubeVirt that an older release started applies nothing while it
// waits for the patch roll of rook-ceph, so rook-ceph must not wait for it.
func TestRookCephDoesNotWaitForAnOlderRollOfKubeVirt(t *testing.T) {
	r, c := kubevirtFixture(t, kubevirtVersion("1.9"))
	createAddon(t, c, Rook, true, "")
	createAddon(t, c, KubeVirt, true, "")
	installRook(t, r, c)
	runReconcile(t, r, KubeVirt)
	checkKubeVirt(t, c, "", "1.9")
	upgradeBedrock(t, r, c)
	runReconcile(t, r, KubeVirt)
	runReconcile(t, r, Rook)
	if release := rookStatus(t, c).ReleaseVersion; release != r.Bundle.Spec.Version {
		t.Fatalf("rook-ceph did not start: %q, %+v", release, condition(t, c, Rook, ConditionVersionCurrent))
	}
}

func TestTheCDIOperatorKeepsTwoReplicasWithThreeControllers(t *testing.T) {
	r, c := kubevirtFixture(t, kubevirtVersion("1.9"))
	ctx := context.Background()
	for _, name := range []string{"control-a", "control-b", "control-c"} {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"bedrock.cloudyfolks.io/role-control-plane": "true"}}}
		if err := c.Create(ctx, node); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Delete(context.Background(), node) })
	}
	createAddon(t, c, KubeVirt, true, "")
	runReconcile(t, r, KubeVirt)
	var operator appsv1.Deployment
	if err := c.Get(ctx, client.ObjectKey{Namespace: "cdi", Name: "cdi-operator"}, &operator); err != nil {
		t.Fatal(err)
	}
	if operator.Spec.Replicas == nil || *operator.Spec.Replicas != 2 {
		t.Fatalf("replicas %v", operator.Spec.Replicas)
	}
}

// A release that lost the AAQ object must not take it from the cluster.
func TestAReleaseWithoutTheAAQObjectKeepsIt(t *testing.T) {
	r, c := kubevirtFixture(t, kubevirtVersion("1.9"))
	createAddon(t, c, KubeVirt, true, "")
	installKubeVirt(t, r, c)
	upgradeBedrock(t, r, c)
	objects := r.Bundle.Addons[KubeVirt]["1.9"]
	r.Bundle.Addons[KubeVirt]["1.9"] = slices.DeleteFunc(slices.Clone(objects), func(obj *unstructured.Unstructured) bool { return obj.GetKind() == "AAQ" })
	runReconcile(t, r, KubeVirt)
	aaq := virtualizationCRs()[2]
	if !exists(c, aaq, aaq.GetNamespace(), aaq.GetName()) {
		t.Fatal("the AAQ object was removed")
	}
}

func TestADeletedKubeVirtAddonRemovesNothing(t *testing.T) {
	r, c := kubevirtFixture(t, kubevirtVersion("1.9"))
	createAddon(t, c, KubeVirt, true, "")
	installKubeVirt(t, r, c)
	updateAddon(t, c, KubeVirt, func(a *platformv1.Addon) { a.Finalizers = []string{Finalizer} })
	addon := getAddon(t, c, KubeVirt)
	if err := c.Delete(context.Background(), &addon); err != nil {
		t.Fatal(err)
	}
	runReconcile(t, r, KubeVirt)
	for _, operator := range virtualizationOperators {
		if !exists(c, &appsv1.Deployment{}, operator.namespace, operator.name) {
			t.Errorf("%s was removed", operator.name)
		}
	}
	for _, cr := range virtualizationCRs() {
		if !exists(c, cr, cr.GetNamespace(), cr.GetName()) {
			t.Errorf("%s was removed", cr.GetKind())
		}
	}
}
