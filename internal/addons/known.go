package addons

import (
	"context"
	"fmt"
	"strconv"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

type Value struct {
	Key      string
	Default  string
	Validate func(string) error
}

type Facts struct {
	Settings         map[string]string
	EnabledAddons    map[string]bool
	CertManagerReady bool
}

type Definition struct {
	Name           string
	EnabledSetting string
	Values         []Value
	Preflight      func(hosts []platformv1.Host) Verdict
	Check          func(Facts) Verdict
	Vars           func(values, settings map[string]string) (map[string]string, error)
	// Prepare makes, before the objects are applied, what they need and what
	// must outlive them.
	Prepare func(ctx context.Context, c client.Client) error
	// Adjust changes the rendered objects for what the variables of the
	// manifests cannot say.
	Adjust func(settings map[string]string, objects []*unstructured.Unstructured) []*unstructured.Unstructured
	// Required addons are part of the platform: they are always on and are
	// never removed. Those that also block maintenance roll one at a time.
	Required bool
	// BlocksMaintenance refuses host maintenance while a roll runs.
	BlocksMaintenance bool
	// After names the addons whose patch roll goes before a roll of this one.
	After []string
	// Start is the health that a change of the version waits for. A patch
	// roll does not ask it, so a new release can repair a broken addon.
	Start func(ctx context.Context, c client.Reader) (ok bool, message string, err error)
	// Complete refuses a version whose rendered objects lack what the addon
	// cannot do without. Such a version is not applied, so it prunes nothing.
	Complete func(version platformv1.ReleaseAddonVersion, objects []*unstructured.Unstructured) error
	// Done says, after the workloads are ready, whether the applied objects
	// finished their own roll.
	Done func(ctx context.Context, c client.Reader, objects []*unstructured.Unstructured) (bool, string, error)
	// Applied says, once per roll and after the workloads are ready, that the
	// version has taken over what it runs itself. It is then recorded in
	// status.appliedVersion.
	Applied func(ctx context.Context, c client.Reader, version platformv1.ReleaseAddonVersion) (bool, string, error)
	// Upgraded ends a roll of an installed addon, after Applied.
	Upgraded func(ctx context.Context, c client.Reader, version platformv1.ReleaseAddonVersion) (bool, string, error)
}

func Known() []Definition {
	return []Definition{kataDefinition(), lokiDefinition(), clustersDefinition(), cnpgDefinition(), registryDefinition(), perconaDefinition(), deschedulerDefinition(), saxessDefinition(), rookDefinition(), kubevirtDefinition(), monitoringDefinition()}
}

func Lookup(name string) (Definition, bool) {
	return findDefinition(Known(), name)
}

func findDefinition(defs []Definition, name string) (Definition, bool) {
	for _, def := range defs {
		if def.Name == name {
			return def, true
		}
	}
	return Definition{}, false
}

func kataDefinition() Definition {
	return Definition{Name: Kata, EnabledSetting: "kata.enabled", Preflight: KataPreflight}
}

func clustersDefinition() Definition {
	return Definition{Name: Clusters, EnabledSetting: "clusters.enabled"}
}

func cnpgDefinition() Definition {
	return Definition{Name: CNPG, EnabledSetting: "cnpg.enabled"}
}

func perconaDefinition() Definition {
	return Definition{Name: PerconaPS, EnabledSetting: "percona-ps.enabled"}
}

func deschedulerDefinition() Definition {
	return Definition{Name: Descheduler, EnabledSetting: "descheduler.enabled", Check: DeschedulerCheck}
}

func lokiDefinition() Definition {
	return Definition{
		Name:           Loki,
		EnabledSetting: "loki.enabled",
		Values: []Value{
			{Key: "persistence.size", Default: "20Gi", Validate: positiveQuantity},
			{Key: "persistence.storage-class", Default: "block", Validate: dnsSubdomain},
		},
		Vars: lokiVars,
	}
}

func positiveQuantity(value string) error {
	quantity, err := resource.ParseQuantity(value)
	if err != nil {
		return err
	}
	if quantity.Sign() <= 0 {
		return fmt.Errorf("quantity %q must be positive", value)
	}
	return nil
}

func dnsSubdomain(value string) error {
	if problems := validation.IsDNS1123Subdomain(value); len(problems) > 0 {
		return fmt.Errorf("%q is not a DNS-1123 subdomain: %s", value, problems[0])
	}
	return nil
}

func lokiVars(values, settings map[string]string) (map[string]string, error) {
	days, err := strconv.Atoi(settings["loki.retention-days"])
	if err != nil || days < 1 {
		return nil, fmt.Errorf("setting loki.retention-days must be a positive whole number, got %q", settings["loki.retention-days"])
	}
	return map[string]string{
		VarName(Loki, "retention"):                 strconv.Itoa(days*24) + "h",
		VarName(Loki, "persistence.size"):          values["persistence.size"],
		VarName(Loki, "persistence.storage-class"): values["persistence.storage-class"],
	}, nil
}
