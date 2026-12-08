package addons

import (
	"fmt"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	RegistryNativeNamespace = "bedrock-oci-registry"

	registryNativeHost          = "registry-native.host"
	registryNativeCacheHost     = "registry-native.cache-host"
	registryNativeCacheUpstream = "registry-native.cache-upstream"
	registryNativeCachePrefix   = "registry-cache"
)

func registryNativeDefinition() Definition {
	return Definition{
		Name:           RegistryNative,
		EnabledSetting: "registry-native.enabled",
		Check:          RegistryNativeCheck,
		Vars:           registryNativeVars,
		Adjust:         registryNativeAdjust,
	}
}

func RegistryNativeCheck(facts Facts) Verdict {
	switch {
	case facts.Settings[registryNativeHost] == "":
		return Verdict{State: VerdictUnknown, Reason: "HostNotSet", Message: "set the Setting " + registryNativeHost}
	case facts.EnabledAddons[Registry]:
		return Verdict{State: VerdictUnknown, Reason: "HarborEnabled", Message: "turn off the addon registry: both addons serve the Registry kind"}
	case !facts.CertManagerReady:
		return Verdict{State: VerdictUnknown, Reason: "CertManagerNotReady", Message: "wait for cert-manager to be ready"}
	}
	return Verdict{State: VerdictPassed, Reason: "Passed", Message: "the registry has its host and cert-manager"}
}

func registryNativeVars(_, settings map[string]string) (map[string]string, error) {
	host := settings[registryNativeHost]
	if host == "" {
		return nil, fmt.Errorf("setting %s must be set", registryNativeHost)
	}
	if cache := settings[registryNativeCacheHost]; cache == host {
		return nil, fmt.Errorf("settings %s and %s must differ", registryNativeHost, registryNativeCacheHost)
	}
	issuer := "bedrock-ca"
	if settings["platform.tls-mode"] == "LetsEncrypt" {
		issuer = "letsencrypt"
	}
	return map[string]string{
		VarName(RegistryNative, "host"):           host,
		VarName(RegistryNative, "bucket"):         settings["registry-native.bucket"],
		VarName(RegistryNative, "issuer"):         issuer,
		VarName(RegistryNative, "cache-host"):     settings[registryNativeCacheHost],
		VarName(RegistryNative, "cache-upstream"): settings[registryNativeCacheUpstream],
		VarName(RegistryNative, "cache-ttl"):      settings["registry-native.cache-ttl"],
	}, nil
}

// registryNativeAdjust leaves the pull-through cache out of a cluster without
// an upstream, and its public route out of a cluster without a cache host.
func registryNativeAdjust(objects []*unstructured.Unstructured, settings map[string]string) ([]*unstructured.Unstructured, error) {
	replicas, err := strconv.ParseInt(settings["registry-native.replicas"], 10, 64)
	if err != nil || replicas < 1 {
		return nil, fmt.Errorf("setting registry-native.replicas must be a positive whole number, got %q", settings["registry-native.replicas"])
	}
	cached := settings[registryNativeCacheUpstream] != ""
	routed := cached && settings[registryNativeCacheHost] != ""
	adjusted := make([]*unstructured.Unstructured, 0, len(objects))
	for _, obj := range objects {
		if strings.HasPrefix(obj.GetName(), registryNativeCachePrefix) {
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
