package addons

import (
	"context"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

func resetAddonsAndSettings(t *testing.T, c client.Client) {
	t.Helper()
	ctx := context.Background()
	var addons platformv1.AddonList
	if err := c.List(ctx, &addons); err != nil {
		t.Fatal(err)
	}
	for i := range addons.Items {
		addon := &addons.Items[i]
		addon.Finalizers = nil
		_ = c.Update(ctx, addon)
		_ = c.Delete(ctx, addon)
	}
	_ = c.DeleteAllOf(ctx, &platformv1.Setting{})
}

func newSeedClient(t *testing.T) client.Client {
	t.Helper()
	c := newClient(t)
	resetAddonsAndSettings(t, c)
	t.Cleanup(func() { resetAddonsAndSettings(t, c) })
	return c
}

func getAddon(t *testing.T, c client.Client, name string) platformv1.Addon {
	t.Helper()
	var addon platformv1.Addon
	if err := c.Get(context.Background(), types.NamespacedName{Name: name}, &addon); err != nil {
		t.Fatal(err)
	}
	return addon
}

func setSetting(t *testing.T, c client.Client, key, value string) {
	t.Helper()
	setting := &platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: key}, Spec: platformv1.SettingSpec{Value: value}}
	if err := c.Create(context.Background(), setting); err != nil {
		t.Fatal(err)
	}
}

func TestSeedCreatesKnownAddons(t *testing.T) {
	c := newSeedClient(t)
	if err := Seed(context.Background(), c, release.Bundle{}); err != nil {
		t.Fatal(err)
	}
	if !getAddon(t, c, "kata").Spec.Enabled || getAddon(t, c, "loki").Spec.Enabled || getAddon(t, c, "clusters").Spec.Enabled {
		t.Fatal("defaults are kata on, loki and clusters off")
	}
	if getAddon(t, c, "kata").Labels["bedrock.cloudyfolks.io/kind"] != "Addon" {
		t.Fatal("kind label missing")
	}
}

func TestSeedOnlyExposesPackagedLegacyProductAddons(t *testing.T) {
	c := newSeedClient(t)
	ctx := context.Background()
	bundle := release.Bundle{Addons: map[string]map[string][]*unstructured.Unstructured{CNPG: nil}}
	if err := Seed(ctx, c, bundle); err != nil {
		t.Fatal(err)
	}
	getAddon(t, c, CNPG)
	for _, name := range []string{PerconaPS, Registry, RegistryNative} {
		var addon platformv1.Addon
		if err := c.Get(ctx, client.ObjectKey{Name: name}, &addon); !apierrors.IsNotFound(err) {
			t.Fatalf("read %s: got %v, want NotFound", name, err)
		}
	}
}

func TestSeedReadsTheInstallSettings(t *testing.T) {
	c := newSeedClient(t)
	setSetting(t, c, "kata.enabled", "false")
	setSetting(t, c, "loki.enabled", "true")
	if err := Seed(context.Background(), c, release.Bundle{}); err != nil {
		t.Fatal(err)
	}
	if getAddon(t, c, "kata").Spec.Enabled || !getAddon(t, c, "loki").Spec.Enabled {
		t.Fatal("the settings were not read")
	}
}

func TestSeedNeverOverwritesUserValues(t *testing.T) {
	c := newSeedClient(t)
	ctx := context.Background()
	addon := &platformv1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "loki"}, Spec: platformv1.AddonSpec{Enabled: true}}
	addon.Spec.Values = jsonOf([]byte(`{"persistence.size":"5Gi"}`))
	if err := c.Create(ctx, addon); err != nil {
		t.Fatal(err)
	}
	before := getAddon(t, c, "loki")
	for range 2 {
		if err := Seed(ctx, c, release.Bundle{}); err != nil {
			t.Fatal(err)
		}
	}
	after := getAddon(t, c, "loki")
	if !after.Spec.Enabled || after.Spec.Values == nil || string(after.Spec.Values.Raw) != string(before.Spec.Values.Raw) || after.ResourceVersion != before.ResourceVersion {
		t.Fatalf("addon changed: %+v", after)
	}
}

func TestSeedKeepsADisabledKata(t *testing.T) {
	c := newSeedClient(t)
	if err := c.Create(context.Background(), &platformv1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "kata"}}); err != nil {
		t.Fatal(err)
	}
	if err := Seed(context.Background(), c, release.Bundle{}); err != nil {
		t.Fatal(err)
	}
	if getAddon(t, c, "kata").Spec.Enabled {
		t.Fatal("kata was enabled")
	}
}
