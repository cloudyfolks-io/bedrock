package addons

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

const (
	RegistryNamespace = "bedrock-registry"

	registryHost          = "registry.host"
	registryCacheHost     = "registry.cache-host"
	registryCacheUpstream = "registry.cache-upstream"
	// The condition that the registry controller writes on the Addon.
	registryRuntime = "RuntimeReady"
)

func registryDefinition() Definition {
	return Definition{
		Name:           Registry,
		EnabledSetting: "registry.enabled",
		Check:          RegistryCheck,
		Vars:           registryVars,
		Done:           registryRolledOut,
	}
}

func RegistryCheck(facts Facts) Verdict {
	switch {
	case facts.Settings[registryHost] == "":
		return Verdict{State: VerdictUnknown, Reason: "HostNotSet", Message: "set the Setting " + registryHost}
	case !facts.CertManagerReady:
		return Verdict{State: VerdictUnknown, Reason: "CertManagerNotReady", Message: "wait for cert-manager to be ready"}
	}
	return Verdict{State: VerdictPassed, Reason: "Passed", Message: "the registry has its host and cert-manager"}
}

func registryVars(_, settings map[string]string) (map[string]string, error) {
	host := settings[registryHost]
	if host == "" {
		return nil, fmt.Errorf("setting %s must be set", registryHost)
	}
	if cache := settings[registryCacheHost]; cache == host {
		return nil, fmt.Errorf("settings %s and %s must differ", registryHost, registryCacheHost)
	}
	issuer := "bedrock-ca"
	if settings["platform.tls-mode"] == "LetsEncrypt" {
		issuer = "letsencrypt"
	}
	return map[string]string{
		VarName(Registry, "host"):           host,
		VarName(Registry, "bucket"):         settings["registry.bucket"],
		VarName(Registry, "issuer"):         issuer,
		VarName(Registry, "cache-host"):     settings[registryCacheHost],
		VarName(Registry, "cache-upstream"): settings[registryCacheUpstream],
		VarName(Registry, "cache-ttl"):      settings["registry.cache-ttl"],
	}, nil
}

// registryRolledOut reads what the registry controller says: the add-on
// manifests hold no workload, the controller renders them.
func registryRolledOut(ctx context.Context, c client.Reader, _ []*unstructured.Unstructured) (bool, string, error) {
	var addon platformv1.Addon
	if err := c.Get(ctx, client.ObjectKey{Name: Registry}, &addon); err != nil {
		return false, "", err
	}
	runtime := meta.FindStatusCondition(addon.Status.Conditions, registryRuntime)
	switch {
	case runtime == nil || runtime.ObservedGeneration != addon.Generation:
		return false, "waiting for the registry controller", nil
	case runtime.Status != metav1.ConditionTrue:
		return false, runtime.Message, nil
	}
	return true, "", nil
}
