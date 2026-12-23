package operator

import (
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/registry"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// setupRegistry starts the registry controllers when the release ships the
// registry addon.
func setupRegistry(mgr ctrl.Manager, bundle release.Bundle) error {
	if _, ok := bundle.Addons[addons.Registry]; !ok {
		return nil
	}
	if err := registry.SetupWithManager(mgr, bundle); err != nil {
		return err
	}
	return (&registry.HostConfigReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr)
}
