package addons

import (
	"context"
	"strconv"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

func settingValues(ctx context.Context, c client.Client) (map[string]string, error) {
	var list platformv1.SettingList
	if err := c.List(ctx, &list); err != nil {
		return nil, err
	}
	return listedSettingValues(list.Items), nil
}

func listedSettingValues(items []platformv1.Setting) map[string]string {
	values := map[string]string{}
	for _, def := range settings.Catalog() {
		values[def.Key] = def.Default
	}
	for _, setting := range items {
		if setting.Spec.Value != "" {
			values[setting.Name] = setting.Spec.Value
		}
	}
	return values
}

func Seed(ctx context.Context, c client.Client, bundle release.Bundle) error {
	values, err := settingValues(ctx, c)
	if err != nil {
		return err
	}
	for _, def := range Known() {
		switch def.Name {
		case Rook, KubeVirt, Monitoring, CNPG, PerconaPS, Registry, SAxess:
			if _, included := bundle.Addons[def.Name]; !included {
				continue
			}
		}
		enabled, _ := strconv.ParseBool(values[def.EnabledSetting])
		enabled = enabled || def.Required
		addon := &platformv1.Addon{
			ObjectMeta: metav1.ObjectMeta{Name: def.Name, Labels: map[string]string{commonv1.LabelKind: "Addon", commonv1.LabelName: def.Name}},
			Spec:       platformv1.AddonSpec{Enabled: enabled},
		}
		if err := c.Create(ctx, addon, client.FieldOwner(platformv1.AddonsFieldManager)); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
	}
	return nil
}

type seeder struct {
	client client.Client
	bundle release.Bundle
}

func (s *seeder) Start(ctx context.Context) error {
	return Seed(ctx, s.client, s.bundle)
}

func (s *seeder) NeedLeaderElection() bool {
	return true
}

func addSeeder(mgr ctrl.Manager, bundle release.Bundle) error {
	return mgr.Add(&seeder{client: mgr.GetClient(), bundle: bundle})
}
