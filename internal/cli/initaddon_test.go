package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/config"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

func TestDefaultAddonImagesAreThoseOfTheNewestVersion(t *testing.T) {
	version := func(line string) platformv1.ReleaseAddonVersion {
		return platformv1.ReleaseAddonVersion{Version: line, Parts: []platformv1.ReleaseComponent{{Name: "rook", Version: line + ".0", Image: "example.test/ceph:" + line}}}
	}
	objects := func(image string) []*unstructured.Unstructured {
		return []*unstructured.Unstructured{{Object: map[string]any{"kind": "Deployment", "spec": map[string]any{"image": image}}}}
	}
	bundle := release.Bundle{
		Spec: platformv1.ReleaseSpec{Addons: []platformv1.ReleaseAddon{
			{Name: "rook-ceph", Versions: []platformv1.ReleaseAddonVersion{version("1.21"), version("1.22")}},
			{Name: "kubevirt", Versions: []platformv1.ReleaseAddonVersion{{Version: "1.9"}}},
		}},
		Addons: map[string]map[string][]*unstructured.Unstructured{
			"rook-ceph": {"1.21": objects("example.test/rook:1.21"), "1.22": objects("example.test/rook:1.22")},
			"kubevirt":  {"1.9": objects("example.test/virt-operator:1.9")},
		},
	}
	for name, want := range map[string][]string{
		"rook-ceph":  {"example.test/rook:1.22", "example.test/ceph:1.22"},
		"kubevirt":   {"example.test/virt-operator:1.9"},
		"monitoring": nil,
	} {
		images, err := defaultAddonImages(bundle, name)
		if err != nil || !slices.Equal(images, want) {
			t.Errorf("%s: images %v, %v, want %v", name, images, err, want)
		}
	}
}

func TestWaitAddonVersionNamesWhatHoldsTheAddon(t *testing.T) {
	c, _ := startEnv(t)
	ctx := context.Background()
	addon := &platformv1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph"}, Spec: platformv1.AddonSpec{Enabled: true}}
	if err := c.Create(ctx, addon); err != nil {
		t.Fatal(err)
	}
	addon.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: "Progressing", Message: "waiting for the Rook operator", LastTransitionTime: metav1.Now()}}
	if err := c.Status().Update(ctx, addon); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	err := waitAddonVersion(short, c, "rook-ceph", testPause)
	if err == nil || !strings.Contains(err.Error(), "Ready=False Progressing: waiting for the Rook operator") {
		t.Fatalf("error %v", err)
	}
	addon.Status.Version = "1.21"
	if err := c.Status().Update(ctx, addon); err != nil {
		t.Fatal(err)
	}
	if err := waitAddonVersion(ctx, c, "rook-ceph", testPause); err != nil {
		t.Fatal(err)
	}
}

func TestInitImportsTheImagesOfMonitoringAndDoesNotWaitForIt(t *testing.T) {
	if !slices.Contains(preloadedAddons, "monitoring") || slices.Contains(requiredAddons, "monitoring") {
		t.Fatalf("preloaded %v, waited for %v", preloadedAddons, requiredAddons)
	}
}

// releaseWithAddons is the test release with the addons rook-ceph, kubevirt and
// monitoring. Monitoring never gets a version there.
func releaseWithAddons(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(filepath.Join("..", "release", "testdata", "good"))); err != nil {
		t.Fatal(err)
	}
	spec, err := os.OpenFile(filepath.Join(dir, "release.yaml"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer spec.Close()
	if _, err := io.WriteString(spec, "addons:\n  - name: rook-ceph\n    versions:\n      - version: \"1.21\"\n        parts:\n          - name: rook\n            version: 1.21.0\n            image: example.test/ceph:v20\n  - name: kubevirt\n    versions:\n      - version: \"1.9\"\n        parts:\n          - name: kubevirt\n            version: v1.9.0\n  - name: monitoring\n    versions:\n      - version: \"92.1\"\n        parts:\n          - name: kube-prometheus-stack\n            version: 92.1.0\n"); err != nil {
		t.Fatal(err)
	}
	version := filepath.Join(dir, "manifests", "addons", "rook-ceph", "1.21")
	if err := os.MkdirAll(version, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(version, "objects.yaml"), []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: rook\n  namespace: rook-ceph\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	virt := filepath.Join(dir, "manifests", "addons", "kubevirt", "1.9")
	if err := os.MkdirAll(virt, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(virt, "objects.yaml"), []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: kubevirt\n  namespace: kubevirt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	monitoring := filepath.Join(dir, "manifests", "addons", "monitoring", "92.1")
	if err := os.MkdirAll(monitoring, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(monitoring, "objects.yaml"), []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: monitoring\n  namespace: monitoring\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRunInitWaitsForTheRequiredAddons(t *testing.T) {
	run := prepareInit(t)
	run.args[slices.Index(run.args, "--release-dir")+1] = releaseWithAddons(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stored := make(chan struct{})
	go func() {
		// The stand-in for the operator installs the addon a moment later, and
		// the storage a moment after that.
		for ctx.Err() == nil {
			var cluster platformv1.Cluster
			if err := run.c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err == nil && cluster.Status.Version != "" {
				break
			}
			time.Sleep(testPause)
		}
		time.Sleep(10 * testPause)
		addon := &platformv1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph"}, Spec: platformv1.AddonSpec{Enabled: true}}
		if err := run.c.Create(ctx, addon); err != nil {
			return
		}
		addon.Status.Version = "1.21"
		if err := run.c.Status().Update(ctx, addon); err != nil {
			return
		}
		time.Sleep(10 * testPause)
		if err := setStorage(ctx, run.c, metav1.ConditionTrue, "Ready"); err != nil {
			return
		}
		time.Sleep(10 * testPause)
		virt := &platformv1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "kubevirt"}, Spec: platformv1.AddonSpec{Enabled: true}}
		if err := run.c.Create(ctx, virt); err != nil {
			return
		}
		close(stored)
		virt.Status.Version = "1.9"
		_ = run.c.Status().Update(ctx, virt)
	}()
	out := runPreparedInit(t, run)
	select {
	case <-stored:
	default:
		t.Fatalf("init returned before the storage and the addons were ready:\n%s", out)
	}
}

func setStorage(ctx context.Context, c client.Client, status metav1.ConditionStatus, reason string) error {
	var cluster platformv1.Cluster
	if err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err != nil {
		return err
	}
	before := cluster.DeepCopy()
	cluster.Status.Conditions = []metav1.Condition{{Type: platformv1.ConditionStorageReady, Status: status, Reason: reason, Message: "of the test", LastTransitionTime: metav1.Now()}}
	return c.Status().Patch(ctx, &cluster, client.MergeFrom(before))
}

func TestWaitStorageEndsWhenInitCannotBringStorageFurther(t *testing.T) {
	c, _ := startEnv(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "cluster.yaml")
	if err := os.WriteFile(path, []byte(initConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	cluster := config.ToCluster(cfg)
	if err := c.Create(ctx, &cluster); err != nil {
		t.Fatal(err)
	}
	wait := func() error {
		short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		return waitStorage(short, c, testPause)
	}
	for reason, want := range map[string]string{
		"WaitingForAddon":    "StorageReady=False WaitingForAddon",
		"Progressing":        "StorageReady=False Progressing",
		"WaitingForQuorum":   "StorageReady=False WaitingForQuorum",
		"Failed":             "storage failed: of the test",
		"NoDevices":          "",
		"DevicesNotAccepted": "",
		"WaitingForIdentity": "",
		"WaitingForHosts":    "",
	} {
		if err := setStorage(ctx, c, metav1.ConditionFalse, reason); err != nil {
			t.Fatal(err)
		}
		switch err := wait(); {
		case want == "" && err != nil:
			t.Errorf("%s: %v", reason, err)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("%s: error %v, want %q", reason, err, want)
		}
	}
}
