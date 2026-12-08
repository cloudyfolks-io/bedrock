package operator

import (
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/cloudyfolks-io/bedrock/internal/container"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// setupBuild registers the Build controllers only for a release that lists
// the optional build component. A core release without it runs no build code.
func setupBuild(mgr ctrl.Manager, bundle release.Bundle) error {
	if !release.Includes(bundle, container.BuildComponent) {
		return nil
	}
	return container.SetupBuildsWithManager(mgr)
}
