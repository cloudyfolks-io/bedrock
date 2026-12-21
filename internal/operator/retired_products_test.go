package operator

import (
	"testing"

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
