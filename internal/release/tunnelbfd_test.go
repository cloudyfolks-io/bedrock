package release

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

var tunnelBFDValues = map[string]string{
	"minRx": "${" + VarTunnelBFDMinRx + "}",
	"minTx": "${" + VarTunnelBFDMinTx + "}",
	"mult":  "${" + VarTunnelBFDMult + "}",
}

// The Settings network.tunnel-bfd-* reach the Fabric chart value
// networking.tunnelBfd, which Fabric v1.2.9 renders into the controller flags
// --tunnel-bfd-* (NB_Global bfd-min-rx, bfd-min-tx and bfd-mult).
func TestFabricValuesCarryTheTunnelBFDSettings(t *testing.T) {
	raw, err := os.ReadFile("../../release/values/fabric.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Networking struct {
			TunnelBfd map[string]string `json:"tunnelBfd"`
		} `json:"networking"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	for key, want := range tunnelBFDValues {
		if got := values.Networking.TunnelBfd[key]; got != want {
			t.Errorf("networking.tunnelBfd.%s = %q, want %q", key, got, want)
		}
	}
}

// A Fabric chart with the tunnel BFD flags must get the placeholders, not a
// number that Helm made of them.
func TestFabricControllerGetsTheTunnelBFDPlaceholders(t *testing.T) {
	args := fabricControllerArgs(t)
	var found []string
	for _, arg := range args {
		if text, _ := arg.(string); strings.HasPrefix(text, "--tunnel-bfd-") {
			found = append(found, text)
		}
	}
	if len(found) == 0 {
		t.Fatal("the vendored Fabric chart renders no --tunnel-bfd-* flags; Fabric v1.2.9 does")
	}
	for flag, key := range map[string]string{"min-rx": "minRx", "min-tx": "minTx", "mult": "mult"} {
		want := fmt.Sprintf("--tunnel-bfd-%s=%s", flag, tunnelBFDValues[key])
		if !strings.Contains(strings.Join(found, " "), want) {
			t.Errorf("controller args %v lack %s", found, want)
		}
	}
}
