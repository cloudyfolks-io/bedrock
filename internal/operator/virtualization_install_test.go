package operator

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

func virtualizationRelease(t *testing.T) release.Bundle {
	t.Helper()
	cfg, err := release.LoadBuildConfig(filepath.Join("..", "..", "release", "components.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Components = slices.DeleteFunc(cfg.Components, func(c release.ComponentConfig) bool { return c.Name != "crds" && c.Name != addons.KubeVirt })
	out := t.TempDir()
	opts := release.BuildOptions{Version: "v9.9.9", Image: "ghcr.io/cloudyfolks-io/bedrock:v9.9.9", Out: out, Helm: "helm", Root: filepath.Join("..", ".."), CacheDir: t.TempDir()}
	if err := release.Build(cfg, opts); err != nil {
		t.Fatal(err)
	}
	bundle, err := release.Load(os.DirFS(out))
	if err != nil {
		t.Fatal(err)
	}
	return bundle
}

// The order of a first installation: the core CRDs, then the operator renders
// KubeVirt and CDI, which waits for the namespace of the addon, and the addon
// installs without waiting for anything of them.
func TestAFirstInstallationBringsUpVirtualizationThroughTheAddon(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	bundle := virtualizationRelease(t)
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}}); err != nil {
		t.Fatal(err)
	}
	createClusterWithStatus(t, ctx, c, platformv1.ClusterStatus{Version: bundle.Spec.Version})
	noHook := func(context.Context, release.Group) error { return nil }
	if err := release.InstallGroup(ctx, c, bundle, nil, release.Gates{}, 100*time.Millisecond, time.Minute, "crds", noHook, noHook); err != nil {
		t.Fatal(err)
	}

	render := &AddonReconciler{Client: c, Bundle: bundle}
	virtualization := func() metav1.Condition {
		input, err := render.input(ctx, getCluster(t, ctx, c))
		if err != nil {
			t.Fatal(err)
		}
		condition, _ := render.reconcileAddon(ctx, virtualizationAddon, input)
		return condition
	}
	if condition := virtualization(); condition.Status != metav1.ConditionFalse {
		t.Fatalf("before the addon %+v", condition)
	}

	installer := &addons.Reconciler{Client: c, Reader: c, Bundle: bundle, Interval: time.Second, ReadyInterval: time.Minute}
	if err := c.Create(ctx, &platformv1.Addon{ObjectMeta: metav1.ObjectMeta{Name: addons.KubeVirt}, Spec: platformv1.AddonSpec{Enabled: true}}); err != nil {
		t.Fatal(err)
	}
	install := func() platformv1.AddonStatus {
		if _, err := installer.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: addons.KubeVirt}}); err != nil {
			t.Fatal(err)
		}
		var addon platformv1.Addon
		if err := c.Get(ctx, client.ObjectKey{Name: addons.KubeVirt}, &addon); err != nil {
			t.Fatal(err)
		}
		return addon.Status
	}
	if status := install(); status.TargetVersion != "1.9" || status.Version != "" {
		t.Fatalf("addon %+v", status)
	}
	if condition := virtualization(); condition.Reason == "ApplyFailed" || condition.Status != metav1.ConditionFalse {
		t.Fatalf("with the addon %+v", condition)
	}

	var operators appsv1.DeploymentList
	if err := c.List(ctx, &operators); err != nil || len(operators.Items) != 3 {
		t.Fatalf("operators %d, %v", len(operators.Items), err)
	}
	for _, deployment := range operators.Items {
		replicas := *deployment.Spec.Replicas
		deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: deployment.Generation, Replicas: replicas, ReadyReplicas: replicas, UpdatedReplicas: replicas, AvailableReplicas: replicas}
		if err := c.Status().Update(ctx, &deployment); err != nil {
			t.Fatal(err)
		}
	}
	report := func(apiVersion, kind, namespace, name string, status map[string]any) {
		live := &unstructured.Unstructured{}
		live.SetAPIVersion(apiVersion)
		live.SetKind(kind)
		if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, live); err != nil {
			t.Fatal(err)
		}
		live.Object["status"] = status
		// The CDI CRD has no status subresource.
		if err := c.Status().Update(ctx, live); err != nil {
			if err := c.Update(ctx, live); err != nil {
				t.Fatal(err)
			}
		}
	}
	report("kubevirt.io/v1", "KubeVirt", "kubevirt", "kubevirt", map[string]any{"phase": "Deployed", "observedKubeVirtVersion": "v1.9.0", "conditions": []any{map[string]any{"type": "Available", "status": "True", "reason": "Test", "message": "", "lastTransitionTime": "2026-01-01T00:00:00Z", "lastProbeTime": "2026-01-01T00:00:00Z"}}})
	report("cdi.kubevirt.io/v1beta1", "CDI", "", "cdi", map[string]any{"phase": "Deployed", "observedVersion": "v1.66.1"})
	report("aaq.kubevirt.io/v1alpha1", "AAQ", "", "aaq", map[string]any{"phase": "Deployed", "observedVersion": "v1.8.0"})
	if status := install(); status.Version != "1.9" || status.TargetVersion != "" {
		t.Fatalf("addon %+v", status)
	}
	if condition := virtualization(); condition.Status != metav1.ConditionTrue {
		t.Fatalf("after the operators %+v", condition)
	}
}
