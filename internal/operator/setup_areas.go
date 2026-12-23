package operator

import (
	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/cloudyfolks-io/bedrock/internal/kinds"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

func setupAreas(mgr ctrl.Manager, bundle release.Bundle) error {
	var required []schema.GroupVersionKind
	for _, group := range bedrockapi.Groups() {
		required = append(required, kinds.OfGroup(mgr.GetScheme(), group)...)
	}
	return kinds.SetupWhenServed(mgr, "bedrock", required, func(mgr ctrl.Manager) error {
		return setupEachArea(mgr, bundle)
	})
}

func setupEachArea(mgr ctrl.Manager, bundle release.Bundle) error {
	for _, setup := range []func(ctrl.Manager, release.Bundle) error{
		setupTenancy, setupImages, setupCompute, setupContainer, setupClusters, setupNetwork, setupBackup, setupObjectStorage, setupDatabase, setupAddons, setupRegistry, setupBuild, setupVolumeTypes,
	} {
		if err := setup(mgr, bundle); err != nil {
			return err
		}
	}
	return nil
}
