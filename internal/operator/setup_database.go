package operator

import (
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/database"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

func setupDatabase(mgr ctrl.Manager, bundle release.Bundle) error {
	_, cnpg := bundle.Addons[addons.CNPG]
	_, percona := bundle.Addons[addons.PerconaPS]
	if !cnpg && !percona {
		return nil
	}
	return database.SetupWithManager(mgr, bundle.Images)
}
