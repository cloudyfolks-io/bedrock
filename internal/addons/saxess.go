package addons

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/cloudyfolks-io/bedrock/internal/dnsname"
)

const (
	SAxessNamespace = "saxess"

	saxessHost              = "saxess.host"
	saxessPublicCertificate = "saxess-public"
	// The add-on shows its URL on the account page, which takes values of at
	// most 128 characters.
	maxSAxessURL = 128
)

var saxessInputSettings = []string{saxessHost, "platform.host", "platform.tls-mode", "objectstorage.public-host", "objectstorage.public-aliases"}

func saxessDefinition() Definition {
	return Definition{
		Name:           SAxess,
		EnabledSetting: "saxess.enabled",
		Check:          SAxessCheck,
		Vars:           saxessVars,
		Adjust:         saxessAdjust,
	}
}

func saxessAddress(settings map[string]string) string {
	if host := settings[saxessHost]; host != "" {
		return host
	}
	return "saxess." + settings["platform.host"]
}

// SAxessCheck keeps what runs on a bad address: a typo must not take the
// second factor of users away.
func SAxessCheck(facts Facts) Verdict {
	host := saxessAddress(facts.Settings)
	switch {
	case facts.Settings["platform.host"] == "":
		return Verdict{State: VerdictUnknown, Reason: "HostNotSet", Message: "set the Setting platform.host"}
	case !facts.CertManagerReady:
		return Verdict{State: VerdictUnknown, Reason: "CertManagerNotReady", Message: "wait for cert-manager to be ready"}
	// The route matches a host without regard to case or a trailing dot, so
	// only the plain form can be compared with the names of Bedrock.
	case !dnsname.Valid(host):
		return Verdict{State: VerdictUnknown, Reason: "HostNotAllowed", Message: fmt.Sprintf("set the Setting %s to a DNS name in lower case: %q is not one", saxessHost, host)}
	case usedByBedrock(host, facts.Settings):
		return Verdict{State: VerdictUnknown, Reason: "HostNotAllowed", Message: "set the Setting " + saxessHost + " to a DNS name of its own: Bedrock already serves " + host}
	case len("https://"+host) > maxSAxessURL:
		return Verdict{State: VerdictUnknown, Reason: "HostNotAllowed", Message: fmt.Sprintf("set the Setting %s: the URL https://%s is longer than %d characters", saxessHost, host, maxSAxessURL)}
	}
	return Verdict{State: VerdictPassed, Reason: "Passed", Message: "the add-on has the address " + host + " and cert-manager"}
}

// usedByBedrock refuses the names that Bedrock routes itself. Code of an add-on
// must not answer on the origin of the sign-in page.
func usedByBedrock(host string, settings map[string]string) bool {
	platform := settings["platform.host"]
	taken := []string{platform, "sso." + platform, "console." + platform, "api." + platform, "upload." + platform, settings[registryHost], settings[registryCacheHost]}
	if slices.Contains(taken, host) {
		return true
	}
	// The object store also serves every name below its own, for bucket names.
	stores := append(strings.Split(settings["objectstorage.public-aliases"], ","), settings["objectstorage.public-host"])
	return slices.ContainsFunc(stores, func(store string) bool {
		store = strings.TrimSpace(store)
		return store != "" && (host == store || strings.HasSuffix(host, "."+store))
	})
}

func saxessVars(_, settings map[string]string) (map[string]string, error) {
	if settings["platform.host"] == "" {
		return nil, fmt.Errorf("setting platform.host must be set")
	}
	issuer := "bedrock-ca"
	if settings["platform.tls-mode"] == "LetsEncrypt" {
		issuer = "letsencrypt"
	}
	return map[string]string{
		VarName(SAxess, "host"):   saxessAddress(settings),
		VarName(SAxess, "issuer"): issuer,
	}, nil
}

// saxessAdjust drops the public certificate in the TLS mode Custom. The route
// then has the platform certificate, which must cover the address.
func saxessAdjust(settings map[string]string, objects []*unstructured.Unstructured) []*unstructured.Unstructured {
	if settings["platform.tls-mode"] != "Custom" {
		return objects
	}
	kept := make([]*unstructured.Unstructured, 0, len(objects))
	for _, obj := range objects {
		if obj.GetKind() == "Certificate" && obj.GetName() == saxessPublicCertificate {
			continue
		}
		if obj.GetKind() == "IngressRoute" {
			obj = obj.DeepCopy()
			obj.Object["spec"].(map[string]any)["tls"] = map[string]any{}
		}
		kept = append(kept, obj)
	}
	return kept
}
