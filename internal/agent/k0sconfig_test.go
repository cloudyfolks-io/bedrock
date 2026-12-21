package agent

import (
	"maps"
	"path/filepath"
	"reflect"
	"testing"

	sigyaml "sigs.k8s.io/yaml"

	"github.com/cloudyfolks-io/bedrock/internal/audit"
	"github.com/cloudyfolks-io/bedrock/internal/authn/apiserver"
)

func readyzCall(root string) string {
	return "/usr/local/bin/k0s kubectl --kubeconfig " + filepath.Join(root, "var/lib/k0s/pki/admin.conf") + " --request-timeout=10s get --raw /readyz"
}

func extraArgsOf(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := sigyaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc["spec"].(map[string]any)["api"].(map[string]any)["extraArgs"].(map[string]any)
}

func TestWithAuthnArgs(t *testing.T) {
	old := []byte("apiVersion: k0s.k0sproject.io/v1beta1\nkind: ClusterConfig\nspec:\n  api:\n    externalAddress: 10.0.10.10\n    extraArgs:\n      default-not-ready-toleration-seconds: \"30\"\n      authentication-token-webhook-cache-ttl: 10s\n  telemetry:\n    enabled: false\n")
	added, changed, err := withAPIServerArgs(old, apiserver.Args())
	if err != nil || !changed {
		t.Fatalf("changed %v err %v", changed, err)
	}
	want := map[string]any{
		"default-not-ready-toleration-seconds":     "30",
		"authentication-token-webhook-cache-ttl":   "10s",
		"authentication-config":                    "/etc/bedrock/authn/authentication.yaml",
		"authentication-token-webhook-config-file": "/etc/bedrock/authn/webhook.kubeconfig",
		"authentication-token-webhook-version":     "v1",
	}
	if got := extraArgsOf(t, added); !reflect.DeepEqual(got, want) {
		t.Fatalf("extraArgs %v", got)
	}
	var doc map[string]any
	if err := sigyaml.Unmarshal(added, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["spec"].(map[string]any)["api"].(map[string]any)["externalAddress"] != "10.0.10.10" || doc["spec"].(map[string]any)["telemetry"] == nil {
		t.Fatalf("other settings must stay: %s", added)
	}
	again, changed, err := withAPIServerArgs(added, apiserver.Args())
	if err != nil || changed || string(again) != string(added) {
		t.Fatalf("a second pass must change nothing: %v %v", changed, err)
	}
	bare, changed, err := withAPIServerArgs([]byte("apiVersion: k0s.k0sproject.io/v1beta1\nkind: ClusterConfig\n"), apiserver.Args())
	if err != nil || !changed || len(extraArgsOf(t, bare)) != 4 {
		t.Fatalf("a config without api gains the four flags: %s %v", bare, err)
	}
	empty, changed, err := withAPIServerArgs(nil, apiserver.Args())
	if err != nil || !changed || len(extraArgsOf(t, empty)) != 4 {
		t.Fatalf("an empty config gains the four flags: %s %v", empty, err)
	}
}

func TestWithAPIServerArgsMergesBothFlagSets(t *testing.T) {
	merged := map[string]string{}
	maps.Copy(merged, apiserver.Args())
	maps.Copy(merged, audit.Args())
	out, changed, err := withAPIServerArgs([]byte(plainConfig), merged)
	if err != nil || !changed {
		t.Fatalf("changed %v err %v", changed, err)
	}
	args := extraArgsOf(t, out)
	for name, value := range merged {
		if args[name] != value {
			t.Errorf("%s = %v, want %s", name, args[name], value)
		}
	}
	if args["default-not-ready-toleration-seconds"] != "30" {
		t.Errorf("a user flag was lost: %v", args)
	}
	again, changed, err := withAPIServerArgs(out, merged)
	if err != nil || changed || string(again) != string(out) {
		t.Fatalf("a second merge must change nothing: %v %v", changed, err)
	}
}
