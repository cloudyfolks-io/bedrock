package addons

import (
	"context"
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

const (
	cephImageOld = "quay.io/ceph/ceph:v20.2.4"
	cephImageNew = "quay.io/ceph/ceph:v21.2.0"
)

func rookVersion(version, operator, image string, from ...string) platformv1.ReleaseAddonVersion {
	return platformv1.ReleaseAddonVersion{Version: version, From: from, Parts: []platformv1.ReleaseComponent{{Name: "rook", Version: operator, Image: image}}}
}

func rookDeployment(namespace, name string, labels map[string]string) *unstructured.Unstructured {
	metadata := map[string]any{"name": name, "namespace": namespace}
	deployment := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment", "metadata": metadata,
		"spec": map[string]any{
			"selector": map[string]any{"matchLabels": map[string]any{"app": name}},
			"template": map[string]any{
				"metadata": map[string]any{"labels": map[string]any{"app": name}},
				"spec":     map[string]any{"containers": []any{map[string]any{"name": "c", "image": "example.test/c"}}},
			},
		},
	}}
	deployment.SetLabels(labels)
	return deployment
}

// rookBundle lists 1.21 and, when two is set, 1.22 after it.
func rookBundle(two bool) release.Bundle {
	bundle := testBundle
	versions := []platformv1.ReleaseAddonVersion{rookVersion("1.21", "1.21.0", cephImageOld)}
	if two {
		versions = append(versions, rookVersion("1.22", "1.22.0", cephImageNew, "1.21"))
	}
	bundle.Spec.Addons = []platformv1.ReleaseAddon{{Name: Rook, Versions: versions}}
	bundle.Addons = map[string]map[string][]*unstructured.Unstructured{Rook: {}}
	for _, version := range versions {
		operator := rookDeployment("rook-ceph", "rook-ceph-operator", map[string]string{"bedrock.cloudyfolks.io/component": Rook})
		namespace := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "rook-ceph"}}}
		bundle.Addons[Rook][version.Version] = []*unstructured.Unstructured{namespace, operator}
	}
	return bundle
}

func rookFixture(t *testing.T, two bool) (*Reconciler, client.Client) {
	t.Helper()
	r, c := newFixture(t)
	r.Bundle = rookBundle(two)
	t.Cleanup(func() { removeRook(t, c) })
	return r, c
}

func removeRook(t *testing.T, c client.Client) {
	t.Helper()
	ctx := context.Background()
	gone := func(obj client.Object) {
		if err := c.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
			t.Error(err)
		}
	}
	for _, name := range []string{"rook-ceph-operator", "rook-ceph-mon-a", "rook-ceph-osd-0", "rook-ceph-osd-1"} {
		gone(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph", Name: name}})
	}
	gone(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "bedrock-system", Name: inventoryName(Rook)}})
	gone(liveCeph())
}

func liveCeph() *unstructured.Unstructured {
	cluster := &unstructured.Unstructured{}
	cluster.SetGroupVersionKind(cephClusterGVK)
	cluster.SetNamespace("rook-ceph")
	cluster.SetName("rook-ceph")
	return cluster
}

func setCeph(t *testing.T, c client.Client, phase, health, image, version string) {
	t.Helper()
	ctx := context.Background()
	cluster := liveCeph()
	if err := c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster); apierrors.IsNotFound(err) {
		cluster.Object["spec"] = map[string]any{}
		if err := c.Create(ctx, cluster); err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	cluster.Object["status"] = map[string]any{"phase": phase, "ceph": map[string]any{"health": health}, "version": map[string]any{"image": image, "version": version}}
	if err := c.Status().Update(ctx, cluster); err != nil {
		t.Fatal(err)
	}
}

// daemon makes or relabels a Deployment that Rook runs for its cluster.
func daemon(t *testing.T, c client.Client, name, rook, ceph string) {
	t.Helper()
	ctx := context.Background()
	labels := map[string]string{"rook_cluster": "rook-ceph", "rook-version": rook, "ceph-version": ceph}
	var live appsv1.Deployment
	err := c.Get(ctx, client.ObjectKey{Namespace: "rook-ceph", Name: name}, &live)
	if apierrors.IsNotFound(err) {
		if err := c.Create(ctx, rookDeployment("rook-ceph", name, labels)); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	live.Labels = labels
	if err := c.Update(ctx, &live); err != nil {
		t.Fatal(err)
	}
}

func setStorageReady(t *testing.T, c client.Client, status metav1.ConditionStatus) {
	t.Helper()
	ctx := context.Background()
	var cluster platformv1.Cluster
	if err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err != nil {
		t.Fatal(err)
	}
	cluster.Status.Conditions = []metav1.Condition{{Type: platformv1.ConditionStorageReady, Status: status, Reason: "Test", Message: "storage", LastTransitionTime: metav1.Now()}}
	if err := c.Status().Update(ctx, &cluster); err != nil {
		t.Fatal(err)
	}
}

func rookStatus(t *testing.T, c client.Client) platformv1.AddonStatus {
	t.Helper()
	return getAddon(t, c, Rook).Status
}

func checkRook(t *testing.T, c client.Client, version, target, applied string) {
	t.Helper()
	status := rookStatus(t, c)
	if status.Version != version || status.TargetVersion != target || status.AppliedVersion != applied {
		t.Errorf("version %q target %q applied %q, want %q, %q and %q", status.Version, status.TargetVersion, status.AppliedVersion, version, target, applied)
	}
}

func markOperatorReady(t *testing.T, c client.Client) {
	t.Helper()
	ctx := context.Background()
	var live appsv1.Deployment
	if err := c.Get(ctx, client.ObjectKey{Namespace: "rook-ceph", Name: "rook-ceph-operator"}, &live); err != nil {
		t.Fatal(err)
	}
	live.Status = appsv1.DeploymentStatus{ObservedGeneration: live.Generation, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	if err := c.Status().Update(ctx, &live); err != nil {
		t.Fatal(err)
	}
}

func installRook(t *testing.T, r *Reconciler, c client.Client) {
	t.Helper()
	runReconcile(t, r, Rook)
	markOperatorReady(t, c)
	runReconcile(t, r, Rook)
}

func TestRookCephIsSeededWithoutASettingAndCarriesNoFinalizer(t *testing.T) {
	r, c := rookFixture(t, false)
	if err := Seed(context.Background(), c, r.Bundle); err != nil {
		t.Fatal(err)
	}
	runReconcile(t, r, Rook)
	addon := getAddon(t, c, Rook)
	if !addon.Spec.Enabled || len(addon.Finalizers) != 0 {
		t.Fatalf("enabled %v, finalizers %v", addon.Spec.Enabled, addon.Finalizers)
	}
}

func TestADeletedRookCephRemovesNothing(t *testing.T) {
	r, c := rookFixture(t, false)
	createAddon(t, c, Rook, true, "")
	installRook(t, r, c)
	// A finalizer that something else put there is taken off without a prune.
	updateAddon(t, c, Rook, func(a *platformv1.Addon) { a.Finalizers = []string{Finalizer} })
	addon := getAddon(t, c, Rook)
	if err := c.Delete(context.Background(), &addon); err != nil {
		t.Fatal(err)
	}
	runReconcile(t, r, Rook)
	if exists(c, &platformv1.Addon{}, "", Rook) {
		t.Error("the Addon stayed")
	}
	if !exists(c, &appsv1.Deployment{}, "rook-ceph", "rook-ceph-operator") {
		t.Error("the Rook operator was removed")
	}
}

func TestAReleaseWithoutRookCephRemovesNothing(t *testing.T) {
	r, c := rookFixture(t, false)
	createAddon(t, c, Rook, true, "")
	installRook(t, r, c)
	r.Bundle.Spec.Addons, r.Bundle.Addons = nil, nil
	runReconcile(t, r, Rook)
	if !exists(c, &appsv1.Deployment{}, "rook-ceph", "rook-ceph-operator") {
		t.Error("the Rook operator was removed")
	}
}

func TestAFirstInstallOfRookIsDoneOnceItIsApplied(t *testing.T) {
	r, c := rookFixture(t, false)
	createAddon(t, c, Rook, true, "")
	runReconcile(t, r, Rook)
	checkRook(t, c, "", "1.21", "")
	markOperatorReady(t, c)
	runReconcile(t, r, Rook)
	checkRook(t, c, "1.21", "", "1.21")
}

func TestARookChangeRunsTheOperatorFirstAndThenCeph(t *testing.T) {
	r, c := rookFixture(t, true)
	createAddon(t, c, Rook, true, "")
	setSpecVersion(t, c, Rook, "1.21")
	installRook(t, r, c)
	setStorageReady(t, c, metav1.ConditionTrue)
	setCeph(t, c, "Ready", "HEALTH_OK", cephImageOld, "20.2.4-0")
	daemon(t, c, "rook-ceph-mon-a", "v1.21.0", "20.2.4-0")
	daemon(t, c, "rook-ceph-osd-0", "v1.21.0", "20.2.4-0")

	setSpecVersion(t, c, Rook, "1.22")
	runReconcile(t, r, Rook)
	// The new operator has not reached the daemons.
	checkRook(t, c, "1.21", "1.22", "")
	daemon(t, c, "rook-ceph-mon-a", "v1.22.0", "20.2.4-0")
	runReconcile(t, r, Rook)
	checkRook(t, c, "1.21", "1.22", "")
	if got := condition(t, c, Rook, "Ready"); !strings.Contains(got.Message, "rook-ceph-osd-0") {
		t.Errorf("Ready %+v", got)
	}

	daemon(t, c, "rook-ceph-osd-0", "v1.22.0", "20.2.4-0")
	runReconcile(t, r, Rook)
	// Ceph may move now, and the roll waits for it.
	checkRook(t, c, "1.21", "1.22", "1.22")
	setCeph(t, c, "Ready", "HEALTH_WARN", cephImageNew, "21.2.0-0")
	runReconcile(t, r, Rook)
	checkRook(t, c, "1.21", "1.22", "1.22")
	setCeph(t, c, "Progressing", "HEALTH_OK", cephImageNew, "21.2.0-0")
	runReconcile(t, r, Rook)
	checkRook(t, c, "1.21", "1.22", "1.22")
	setCeph(t, c, "Ready", "HEALTH_OK", cephImageNew, "21.2.0-0")
	runReconcile(t, r, Rook)
	// Rook has found the new version, and the daemons still run the old one.
	checkRook(t, c, "1.21", "1.22", "1.22")
	daemon(t, c, "rook-ceph-mon-a", "v1.22.0", "21.2.0-0")
	daemon(t, c, "rook-ceph-osd-0", "v1.22.0", "21.2.0-0")
	runReconcile(t, r, Rook)
	checkRook(t, c, "1.22", "", "1.22")
}

func TestARookPatchRollWaitsForCephAndForgetsWhatWasApplied(t *testing.T) {
	r, c := rookFixture(t, false)
	createAddon(t, c, Rook, true, "")
	installRook(t, r, c)
	daemon(t, c, "rook-ceph-mon-a", "v1.20.9", "20.2.4-0")
	setCeph(t, c, "Ready", "HEALTH_OK", cephImageOld, "20.2.4-0")
	upgradeBedrock(t, r, c)
	runReconcile(t, r, Rook)
	checkRook(t, c, "1.21", "1.21", "")
	daemon(t, c, "rook-ceph-mon-a", "v1.21.0", "20.2.4-0")
	setCeph(t, c, "Ready", "HEALTH_ERR", cephImageOld, "20.2.4-0")
	runReconcile(t, r, Rook)
	checkRook(t, c, "1.21", "1.21", "1.21")
	setCeph(t, c, "Ready", "HEALTH_OK", cephImageOld, "20.2.4-0")
	runReconcile(t, r, Rook)
	checkRook(t, c, "1.21", "", "1.21")
}

func TestASickCephBlocksAChangeOfTheRookVersion(t *testing.T) {
	for name, sick := range map[string]func(*testing.T, client.Client){
		"storage not ready": func(t *testing.T, c client.Client) {
			setStorageReady(t, c, metav1.ConditionFalse)
		},
		"two Ceph versions": func(t *testing.T, c client.Client) {
			daemon(t, c, "rook-ceph-osd-0", "v1.21.0", "19.2.3-0")
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, c := rookFixture(t, true)
			createAddon(t, c, Rook, true, "")
			setSpecVersion(t, c, Rook, "1.21")
			installRook(t, r, c)
			setStorageReady(t, c, metav1.ConditionTrue)
			setCeph(t, c, "Ready", "HEALTH_OK", cephImageOld, "20.2.4-0")
			daemon(t, c, "rook-ceph-mon-a", "v1.21.0", "20.2.4-0")
			sick(t, c)
			setSpecVersion(t, c, Rook, "1.22")
			runReconcile(t, r, Rook)
			checkRook(t, c, "1.21", "", "1.21")
			if got := condition(t, c, Rook, ConditionVersionCurrent); got.Reason != "WaitingForHealth" {
				t.Errorf("VersionCurrent %+v", got)
			}
		})
	}
}

func TestWithoutACephClusterTheRookGatesPass(t *testing.T) {
	r, c := rookFixture(t, true)
	createAddon(t, c, Rook, true, "")
	setSpecVersion(t, c, Rook, "1.21")
	installRook(t, r, c)
	setSpecVersion(t, c, Rook, "1.22")
	installRook(t, r, c)
	checkRook(t, c, "1.22", "", "1.22")
}

func TestAnOSDOfAHostThatLeftTheCephClusterIsNamed(t *testing.T) {
	_, c := rookFixture(t, false)
	ctx := context.Background()
	cluster := liveCeph()
	cluster.Object["spec"] = map[string]any{"storage": map[string]any{"nodes": []any{map[string]any{"name": "node-1"}}}}
	if err := c.Create(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	osd := func(name, host string) {
		t.Helper()
		deployment := rookDeployment("rook-ceph", name, map[string]string{"app": "rook-ceph-osd", "rook_cluster": "rook-ceph", "rook-version": "v1.20.0"})
		if err := unstructured.SetNestedStringMap(deployment.Object, map[string]string{"kubernetes.io/hostname": host}, "spec", "template", "spec", "nodeSelector"); err != nil {
			t.Fatal(err)
		}
		if err := c.Create(ctx, deployment); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want string) {
		t.Helper()
		ok, message, err := rookApplied(ctx, c, rookVersion("1.21", "1.21.0", cephImageOld))
		if err != nil || ok || message != want {
			t.Errorf("applied %v, %q, %v, want %q", ok, message, err, want)
		}
	}
	osd("rook-ceph-osd-0", "node-1")
	check("waiting for Rook v1.21.0 to update rook-ceph-osd-0")
	osd("rook-ceph-osd-1", "node-2")
	check("waiting for Rook v1.21.0 to update rook-ceph-osd-0, rook-ceph-osd-1; Rook never updates rook-ceph-osd-1, their host is not in the CephCluster: see docs/addons.md#an-osd-that-rook-left-behind")
}
