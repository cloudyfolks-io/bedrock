package operator

import (
	"fmt"

	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/registry"
	"github.com/cloudyfolks-io/bedrock/internal/registry/native"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// setupRegistry starts the controllers of the registry that the release
// ships. Harbor and the native registry both serve the Registry kind, so a
// release can hold only one of them.
func setupRegistry(mgr ctrl.Manager, bundle release.Bundle) error {
	_, harbor := bundle.Addons[addons.Registry]
	_, distribution := bundle.Addons[addons.RegistryNative]
	switch {
	case harbor && distribution:
		return fmt.Errorf("the release holds the addons %s and %s: both serve the Registry kind", addons.Registry, addons.RegistryNative)
	case harbor:
		return registry.SetupWithManager(mgr)
	case distribution:
		return native.SetupWithManager(mgr)
	}
	return nil
}
