package operator

import (
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/registry"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

func setupRegistry(mgr ctrl.Manager, bundle release.Bundle) error {
	if _, included := bundle.Addons[addons.Registry]; !included {
		return nil
	}
	return registry.SetupWithManager(mgr)
}
