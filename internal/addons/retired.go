package addons

import (
	"context"
	"fmt"
	"slices"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
)

// CheckRetiredProducts stops an upgrade from removing a legacy product that
// still has live configuration, resources, or an applied add-on inventory.
func CheckRetiredProducts(ctx context.Context, c client.Reader, running string, target v1alpha1.ReleaseSpec) error {
	var source v1alpha1.Release
	if running != "" && (!hasComponent(target, CNPG) || !hasComponent(target, PerconaPS) || !hasComponent(target, Registry)) {
		err := c.Get(ctx, client.ObjectKey{Name: running}, &source)
		if err := ignoreAbsentAPI(ctx, c, "releases."+v1alpha1.GroupVersion.Group, err); err != nil {
			return fmt.Errorf("check running release %s: %w", running, err)
		}
	}
	ready := meta.FindStatusCondition(source.Status.Conditions, v1alpha1.ConditionReady)
	verified := ready != nil && ready.Status == metav1.ConditionTrue && ready.Reason == "Embedded" &&
		ready.ObservedGeneration == source.Generation && len(source.Spec.Components) != 0
	retired := func(name string) bool {
		return !hasComponent(target, name) && (!verified || hasComponent(source.Spec, name))
	}
	for _, name := range []string{CNPG, PerconaPS, Registry} {
		if !retired(name) {
			continue
		}
		var addon v1alpha1.Addon
		err := c.Get(ctx, client.ObjectKey{Name: name}, &addon)
		if err := ignoreAbsentAPI(ctx, c, "addons."+v1alpha1.GroupVersion.Group, err); err != nil {
			return fmt.Errorf("check retired add-on %s: %w", name, err)
		}
		if addon.Spec.Enabled {
			return fmt.Errorf("release removes add-on %s, which is still enabled", name)
		}
		inventory, err := readInventory(ctx, c, name)
		if err != nil {
			return fmt.Errorf("check retired add-on %s inventory: %w", name, err)
		}
		if len(inventory) != 0 {
			return fmt.Errorf("release removes add-on %s, which still has an applied inventory", name)
		}
	}
	if retired(CNPG) {
		cnpg := schema.GroupVersion{Group: "postgresql.cnpg.io", Version: "v1"}
		if err := checkRemovedKind(ctx, c, cnpg.WithKind("Cluster"), "clusters", ""); err != nil {
			return err
		}
	}
	if retired(PerconaPS) {
		percona := schema.GroupVersion{Group: "ps.percona.com", Version: "v1"}
		if err := checkRemovedKind(ctx, c, percona.WithKind("PerconaServerMySQL"), "perconaservermysqls", v1alpha1.DatabasePlatformNamespace); err != nil {
			return err
		}
	}
	if !hasComponent(target, CNPG) && !hasComponent(target, PerconaPS) && (retired(CNPG) || retired(PerconaPS)) {
		var enabled v1alpha1.Setting
		err := c.Get(ctx, client.ObjectKey{Name: "database.enabled"}, &enabled)
		if err := ignoreAbsentAPI(ctx, c, "settings."+v1alpha1.GroupVersion.Group, err); err != nil {
			return fmt.Errorf("check retired managed database setting: %w", err)
		}
		if value := enabled.Spec.Value; value != "" {
			active, err := strconv.ParseBool(value)
			if err != nil || active {
				return fmt.Errorf("release removes managed database engines while database.enabled is %q", value)
			}
		}
		if err := checkRemovedKind(ctx, c, v1alpha1.GroupVersion.WithKind("Database"), "databases", ""); err != nil {
			return err
		}
		if err := checkRemovedKind(ctx, c, v1alpha1.GroupVersion.WithKind("DatabaseUser"), "databaseusers", ""); err != nil {
			return err
		}
		if err := checkRemovedKind(ctx, c, v1alpha1.GroupVersion.WithKind("DatabaseSchema"), "databaseschemas", ""); err != nil {
			return err
		}
		var claims corev1.PersistentVolumeClaimList
		if err := c.List(ctx, &claims, client.InNamespace(v1alpha1.DatabasePlatformNamespace), client.Limit(1)); err != nil {
			return fmt.Errorf("check retired database claims: %w", err)
		}
		if len(claims.Items) != 0 || claims.Continue != "" {
			return fmt.Errorf("release removes managed databases while %s still holds volume claims", v1alpha1.DatabasePlatformNamespace)
		}
	}
	if retired(Registry) {
		if err := checkRemovedKind(ctx, c, v1alpha1.GroupVersion.WithKind("Registry"), "registries", ""); err != nil {
			return err
		}
		if err := checkRemovedKind(ctx, c, v1alpha1.GroupVersion.WithKind("RegistryCredential"), "registrycredentials", ""); err != nil {
			return err
		}
		if !retired(CNPG) {
			if err := checkRemovedKind(ctx, c, schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"}, "clusters", "bedrock-registry"); err != nil {
				return err
			}
		}
		var registry appsv1.Deployment
		err := c.Get(ctx, client.ObjectKey{Namespace: "bedrock-registry", Name: "harbor-registry"}, &registry)
		if err == nil {
			return fmt.Errorf("release removes Harbor while bedrock-registry/harbor-registry exists")
		}
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("check retired Harbor deployment: %w", err)
		}
	}
	return nil
}

func hasComponent(spec v1alpha1.ReleaseSpec, name string) bool {
	return slices.ContainsFunc(spec.Components, func(component v1alpha1.ReleaseComponent) bool {
		return component.Name == name
	})
}

func ignoreAbsentAPI(ctx context.Context, c client.Reader, name string, err error) error {
	if !meta.IsNoMatchError(err) {
		return client.IgnoreNotFound(err)
	}
	if lookupErr := readProductCRD(ctx, c, name); lookupErr != nil {
		return client.IgnoreNotFound(lookupErr)
	}
	return err
}

func readProductCRD(ctx context.Context, c client.Reader, name string) error {
	var crd unstructured.Unstructured
	crd.SetAPIVersion("apiextensions.k8s.io/v1")
	crd.SetKind("CustomResourceDefinition")
	return c.Get(ctx, client.ObjectKey{Name: name}, &crd)
}

func checkRemovedKind(ctx context.Context, c client.Reader, kind schema.GroupVersionKind, resource, namespace string) error {
	if err := readProductCRD(ctx, c, resource+"."+kind.Group); err != nil {
		return client.IgnoreNotFound(err)
	}
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(kind.GroupVersion().WithKind(kind.Kind + "List"))
	if err := c.List(ctx, &list, client.InNamespace(namespace), client.Limit(1)); err != nil {
		return fmt.Errorf("check retired %s resources: %w", kind.String(), err)
	}
	if len(list.Items) != 0 || list.GetContinue() != "" {
		return fmt.Errorf("release removes a product that still has %s resources", kind.Kind)
	}
	return nil
}
