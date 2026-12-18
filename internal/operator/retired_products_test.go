package operator

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

func TestCoreBundleDoesNotStartLegacyProductControllers(t *testing.T) {
	if err := setupDatabase(nil, release.Bundle{}); err != nil {
		t.Fatal(err)
	}
	if err := setupRegistry(nil, release.Bundle{}); err != nil {
		t.Fatal(err)
	}
}

func TestReleaseWithoutTheBuildComponentStartsNoBuildControllers(t *testing.T) {
	if err := setupBuild(nil, release.Bundle{}); err != nil {
		t.Fatal(err)
	}
	other := release.Bundle{Spec: v1alpha1.ReleaseSpec{Components: []v1alpha1.ReleaseComponent{{Name: "bedrock"}, {Name: "kata"}}}}
	if err := setupBuild(nil, other); err != nil {
		t.Fatal(err)
	}
	with := release.Bundle{Spec: v1alpha1.ReleaseSpec{Components: []v1alpha1.ReleaseComponent{{Name: "bedrock"}, {Name: "build"}}}}
	if !release.Includes(with, "build") || release.Includes(other, "build") {
		t.Fatal("the build component decides whether the release includes the Build product")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("a release with the build component must register the Build controllers with the manager")
		}
	}()
	_ = setupBuild(nil, with)
}

func TestTargetUpgradeRechecksRetiredProductsBeforeChangingTheCluster(t *testing.T) {
	scheme, err := Scheme()
	if err != nil {
		t.Fatal(err)
	}
	addon := &v1alpha1.Addon{
		ObjectMeta: metav1.ObjectMeta{Name: "registry"},
		Spec:       v1alpha1.AddonSpec{Enabled: true},
	}
	env := upgradeEnv{
		Client:    fake.NewClientBuilder().WithScheme(scheme).Build(),
		APIReader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(addon).Build(),
		Bundle:    release.Bundle{Spec: v1alpha1.ReleaseSpec{Version: "v0.6.0"}},
	}
	cluster := v1alpha1.Cluster{Status: v1alpha1.ClusterStatus{
		Upgrade: &v1alpha1.UpgradeStatus{To: "v0.6.0"},
	}}
	for phase, run := range map[string]phaseFunc{
		v1alpha1.PhaseControlPlane: controlPlane,
		v1alpha1.PhaseComponents:   components,
	} {
		t.Run(phase, func(t *testing.T) {
			cluster.Status.Phase = phase
			result, err := run(context.Background(), env, cluster)
			if err != nil || !strings.Contains(result.Failure, "registry, which is still enabled") {
				t.Fatalf("got %+v, %v; want enabled registry refusal", result, err)
			}
		})
	}
}
