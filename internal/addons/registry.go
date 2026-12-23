package addons

import (
	"fmt"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	RegistryNamespace = "bedrock-registry"

	registryHost          = "registry.host"
	registryCacheHost     = "registry.cache-host"
	registryCacheUpstream = "registry.cache-upstream"
	registryCachePrefix   = "registry-cache"
)

func registryDefinition() Definition {
	return Definition{
		Name:           Registry,
		EnabledSetting: "registry.enabled",
		Check:          RegistryCheck,
		Vars:           registryVars,
		Adjust:         registryAdjust,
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

// registryAdjust leaves the pull-through cache out of a cluster without
// an upstream, and its public route out of a cluster without a cache host.
func registryAdjust(objects []*unstructured.Unstructured, settings map[string]string) ([]*unstructured.Unstructured, error) {
	replicas, err := strconv.ParseInt(settings["registry.replicas"], 10, 64)
	if err != nil || replicas < 1 {
		return nil, fmt.Errorf("setting registry.replicas must be a positive whole number, got %q", settings["registry.replicas"])
	}
	cached := settings[registryCacheUpstream] != ""
	routed := cached && settings[registryCacheHost] != ""
	adjusted := make([]*unstructured.Unstructured, 0, len(objects))
	for _, obj := range objects {
		if strings.HasPrefix(obj.GetName(), registryCachePrefix) {
			edge := obj.GetKind() == "Certificate" || obj.GetKind() == "IngressRoute"
			if !cached || (edge && !routed) {
				continue
			}
		}
		copied := obj.DeepCopy()
		if copied.GetKind() == "Deployment" {
			if err := unstructured.SetNestedField(copied.Object, replicas, "spec", "replicas"); err != nil {
				return nil, err
			}
		}
		adjusted = append(adjusted, copied)
	}
	return adjusted, nil
}
