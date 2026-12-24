package operator

import (
	"context"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

func rookReleaseBundle(releaseVersion string) release.Bundle {
	version := func(line, image string) platformv1.ReleaseAddonVersion {
		return platformv1.ReleaseAddonVersion{Version: line, Parts: []platformv1.ReleaseComponent{{Name: "rook", Version: line + ".0", Image: image}}}
	}
	bundle := release.Bundle{}
	bundle.Spec.Version = releaseVersion
	bundle.Spec.Addons = []platformv1.ReleaseAddon{{Name: "rook-ceph", Versions: []platformv1.ReleaseAddonVersion{version("1.21", "quay.io/ceph/ceph:v20.2.4"), version("1.22", "quay.io/ceph/ceph:v21.2.0")}}}
	return bundle
}

func TestTheCephImageDoesNotMoveBeforeRook(t *testing.T) {
	c, _ := startTestEnvWithCRDs(t, filepath.Join("..", "..", "test", "crds", "rook", "1.21"))
	ctx := context.Background()
	bundle := rookReleaseBundle("v2.0.0")
	check := func(when, want string) {
		t.Helper()
		got, err := cephImage(ctx, c, bundle)
		if err != nil || got != want {
			t.Errorf("%s: image %q, %v, want %q", when, got, err, want)
		}
	}
	record := func(releaseVersion, applied string) {
		t.Helper()
		var addon platformv1.Addon
		if err := c.Get(ctx, client.ObjectKey{Name: "rook-ceph"}, &addon); err != nil {
			t.Fatal(err)
		}
		addon.Status.ReleaseVersion, addon.Status.AppliedVersion = releaseVersion, applied
		if err := c.Status().Update(ctx, &addon); err != nil {
			t.Fatal(err)
		}
	}

	check("no addon and no CephCluster", "")
	createValid(t, c, &platformv1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph"}, Spec: platformv1.AddonSpec{Enabled: true}})
	record("v2.0.0", "")
	check("a first roll that runs", "")
	record("v2.0.0", "1.21")
	check("the operator of the version is there", "quay.io/ceph/ceph:v20.2.4")

	createValid(t, c, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: storageNamespace}})
	live := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "ceph.rook.io/v1",
		"kind":       "CephCluster",
		"metadata":   map[string]any{"name": storageNamespace, "namespace": storageNamespace},
		"spec":       map[string]any{"cephVersion": map[string]any{"image": "example.test/ceph:v19"}},
	}}
	createValid(t, c, live)

	record("v2.0.0", "1.22")
	check("the operator of the new version is there", "quay.io/ceph/ceph:v21.2.0")
	record("v2.0.0", "")
	check("a change that waits for Rook", "example.test/ceph:v19")
	record("v1.0.0", "1.22")
	check("a new Bedrock release whose patch roll has not run", "example.test/ceph:v19")
}

func TestRenderStorageWaitsForRookWithoutAnImage(t *testing.T) {
	in := storageInput([]platformv1.Host{osdHost("a", "/dev/sdb")}, "1")
	in.CephImage = ""
	out, err := RenderStorage(in)
	if err != nil {
		t.Fatal(err)
	}
	if out.SkipReason != "WaitingForAddon" || len(out.Objects) != 0 {
		t.Fatalf("rendered %+v", out)
	}
}

// Every Ceph CR that the operator renders is valid for each Rook version that
// the release lists: the CephCluster of one Bedrock release meets the CRDs of
// the newest version and the daemons of an older one.
func TestCephObjectsApplyAgainstEveryListedRookVersion(t *testing.T) {
	cfg, err := release.LoadBuildConfig(filepath.Join("..", "..", "release", "components.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var versions []string
	for _, component := range cfg.Components {
		if component.Name != "rook-ceph" {
			continue
		}
		for _, version := range component.Versions {
			versions = append(versions, version.Version)
		}
	}
	if len(versions) == 0 {
		t.Fatal("the release lists no rook-ceph version")
	}
	for _, version := range versions {
		t.Run(version, func(t *testing.T) {
			c, _ := startTestEnvWithCRDs(t, filepath.Join("..", "..", "test", "crds", "rook", version))
			ctx := context.Background()
			if err := client.IgnoreAlreadyExists(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: storageNamespace}})); err != nil {
				t.Fatal(err)
			}
			hosts := []platformv1.Host{osdHost("a", "/dev/sdb"), osdHost("b", "/dev/sdb"), osdHost("c", "/dev/sdb")}
			out, err := RenderStorage(storageInput(hosts, "3"))
			if err != nil {
				t.Fatal(err)
			}
			applied := 0
			for _, obj := range out.Objects {
				if obj.GroupVersionKind().Group != "ceph.rook.io" {
					continue
				}
				if err := c.Patch(ctx, obj.DeepCopy(), client.Apply, client.FieldOwner(platformv1.OperatorFieldManager), client.FieldValidation(metav1.FieldValidationStrict), client.DryRunAll); err != nil {
					t.Errorf("%s %s: %v", obj.GetKind(), obj.GetName(), err)
				}
				applied++
			}
			if applied < 4 {
				t.Errorf("only %d Ceph objects rendered", applied)
			}
		})
	}
}

// recordRook is the addon rook-ceph after its operator has taken over, for the
// release of storageInput.
func recordRook(t *testing.T, c client.Client) {
	t.Helper()
	addon := &platformv1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph"}, Spec: platformv1.AddonSpec{Enabled: true}}
	createValid(t, c, addon)
	addon.Status.ReleaseVersion, addon.Status.AppliedVersion = "v0.1.0-test", "1.21"
	if err := c.Status().Update(context.Background(), addon); err != nil {
		t.Fatal(err)
	}
}
