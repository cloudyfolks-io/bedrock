package operator

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/agent"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// shippedCore writes a release directory with the CRDs and the bedrock group
// that this tree ships, for the given version.
func shippedCore(t *testing.T, dir, version string) string {
	t.Helper()
	image := "ghcr.io/cloudyfolks-io/bedrock:" + version
	write := func(name, content string) {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("release.yaml", "version: "+version+"\nimage: "+image+"\nk0sVersion: v1.36.8+k0s.0\ncomponents:\n  - name: rook\n    version: 1.21.0\n    image: quay.io/ceph/ceph:v20.2.4\n")
	write("images.txt", image+"\n")
	for _, group := range []string{"00-crds", "90-bedrock"} {
		source := os.DirFS(filepath.Join("..", "..", "manifests", group))
		err := fs.WalkDir(source, ".", func(name string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			raw, err := fs.ReadFile(source, name)
			write(filepath.Join("manifests", group, name), strings.ReplaceAll(string(raw), "ghcr.io/cloudyfolks-io/bedrock:dev", image))
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return image
}

func loadCore(t *testing.T, dir string) release.Bundle {
	t.Helper()
	bundle, err := release.Load(os.DirFS(dir))
	if err != nil {
		t.Fatal(err)
	}
	return bundle
}

func operatorGates() release.Gates {
	ready := func(*unstructured.Unstructured) release.Readiness { return release.Readiness{Ready: true} }
	return release.Gates{schema.GroupKind{Group: "apps", Kind: "Deployment"}: ready}
}

func TestTheNewOperatorTakesOverWhatTheAgentApplied(t *testing.T) {
	c, cfg := StartTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := apiextensionsv1.AddToScheme(c.Scheme()); err != nil {
		t.Fatal(err)
	}

	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}}); err != nil {
		t.Fatal(err)
	}
	before := t.TempDir()
	shippedCore(t, before, "v1.0.0")
	vars, err := release.Vars(ctx, c, "10.0.0.10")
	if err != nil {
		t.Fatal(err)
	}
	if err := release.InstallGroups(ctx, c, loadCore(t, before), vars, operatorGates(), 100*time.Millisecond, time.Minute, func(release.Group, error) {}, release.SkipHook, release.SkipHook); err != nil {
		t.Fatal(err)
	}
	createClusterWithStatus(t, ctx, c, platformv1.ClusterStatus{Version: "v1.0.0"})
	host := &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "cp-0"}, Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleControlPlane}}}
	if err := c.Create(ctx, host); err != nil {
		t.Fatal(err)
	}
	host.Status.AgentVersion, host.Status.K0sVersion = "v2.0.0", "v1.36.8+k0s.0"
	if err := c.Status().Update(ctx, host); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	dir := filepath.Join(root, agent.ReleaseDir, "v2.0.0")
	image := shippedCore(t, dir, "v2.0.0")
	admin := filepath.Join(root, "var/lib/k0s/pki/admin.conf")
	if err := os.MkdirAll(filepath.Dir(admin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(admin, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rollout := &agent.CoreRollout{Log: func(line string) { t.Log(line) }}
	deps := agent.Deps{Root: root, Version: "v2.0.0", Now: time.Now, AdminClient: func(string) (client.Client, error) { return c, nil }}
	if err := rollout.Run(ctx, deps); err != nil {
		t.Fatal(err)
	}

	applied := coreVersions(t, ctx, c)
	var deployment appsv1.Deployment
	if err := c.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: operatorDeployment}, &deployment); err != nil {
		t.Fatal(err)
	}
	if got := deployment.Spec.Template.Spec.Containers[0].Image; got != image {
		t.Fatalf("operator image %s", got)
	}

	startClusterReconciler(t, ctx, cfg, &ClusterReconciler{Bundle: loadCore(t, dir), Gates: operatorGates(), Interval: 200 * time.Millisecond, GroupTimeout: time.Minute})
	waitFor(t, func() bool { return getCluster(t, ctx, c).Status.Version == "v2.0.0" })
	got := getCluster(t, ctx, c)
	if commonv1.IsConditionTrue(got.Status.Conditions, commonv1.ConditionDegraded) {
		t.Fatalf("conditions %+v", got.Status.Conditions)
	}
	for name, resourceVersion := range coreVersions(t, ctx, c) {
		if applied[name] != resourceVersion {
			t.Errorf("the operator changed %s after the agent applied it", name)
		}
	}
}

// coreVersions are the resource versions of the CRDs and of the operator.
func coreVersions(t *testing.T, ctx context.Context, c client.Client) map[string]string {
	t.Helper()
	var crds apiextensionsv1.CustomResourceDefinitionList
	if err := c.List(ctx, &crds); err != nil {
		t.Fatal(err)
	}
	var deployment appsv1.Deployment
	if err := c.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: operatorDeployment}, &deployment); err != nil {
		t.Fatal(err)
	}
	var account corev1.ServiceAccount
	if err := c.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: operatorDeployment}, &account); err != nil {
		t.Fatal(err)
	}
	versions := map[string]string{"the Deployment": deployment.ResourceVersion, "the ServiceAccount": account.ResourceVersion}
	for _, crd := range crds.Items {
		versions[crd.Name] = crd.ResourceVersion
	}
	return versions
}
