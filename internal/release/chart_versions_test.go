package release

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	sigyaml "sigs.k8s.io/yaml"
)

// The release records each chart component's version, and an operator reads
// it as the version that runs. A vendored chart left behind a pin bump makes
// that record wrong.
func TestVendoredChartsMatchTheirComponentVersions(t *testing.T) {
	root := filepath.Join("..", "..")
	cfg, err := LoadBuildConfig(filepath.Join(root, "release", "components.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	optional, err := filepath.Glob(filepath.Join(root, "release", "optional", "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg, err = WithOptional(cfg, optional...); err != nil {
		t.Fatal(err)
	}
	charts := 0
	for _, component := range cfg.Components {
		if component.Chart == "" {
			continue
		}
		charts++
		chart := vendoredChart(t, filepath.Join(root, component.Chart))
		if chart.Version != component.Version {
			t.Errorf("component %s pins version %q, but %s is chart version %q", component.Name, component.Version, component.Chart, chart.Version)
		}
	}
	if charts == 0 {
		t.Fatal("no chart component was checked")
	}
}

func TestVendoredFabricChartMatchesThePinnedImage(t *testing.T) {
	root := filepath.Join("..", "..")
	raw, err := os.ReadFile(filepath.Join(root, "release", "values", "fabric.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	image, err := FabricImageFromValues(raw)
	if err != nil {
		t.Fatal(err)
	}
	tagged, _, _ := strings.Cut(image, "@")
	version := tagged[strings.LastIndexByte(tagged, ':')+1:]
	chart := vendoredChart(t, filepath.Join(root, "charts", "fabric"))
	crds := vendoredChart(t, filepath.Join(root, "charts", "fabric", "charts", "fabric-crds"))
	if chart.AppVersion != version || "v"+chart.Version != version || "v"+crds.Version != version {
		t.Fatalf("the Fabric image is %s, but the vendored chart is %s (app %s) with CRD chart %s", version, chart.Version, chart.AppVersion, crds.Version)
	}
	for _, dependency := range chart.Dependencies {
		if dependency.Name == "fabric-crds" && "v"+dependency.Version != version {
			t.Fatalf("the Fabric chart depends on fabric-crds %s, want %s", dependency.Version, version)
		}
	}
}

type chartMetadata struct {
	Version      string `json:"version"`
	AppVersion   string `json:"appVersion"`
	Dependencies []struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"dependencies"`
}

func vendoredChart(t *testing.T, dir string) chartMetadata {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "Chart.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var chart chartMetadata
	if err := sigyaml.Unmarshal(raw, &chart); err != nil {
		t.Fatalf("parse %s/Chart.yaml: %v", dir, err)
	}
	return chart
}
