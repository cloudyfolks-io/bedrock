package release

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	sigyaml "sigs.k8s.io/yaml"
)

var fabricDevPin = regexp.MustCompile(`tag: dev-[0-9a-f]{40}@sha256:[0-9a-f]{64}\n`)

// The release records each chart component's version, and an operator reads
// it as the version that runs. A vendored chart left behind a pin bump makes
// that record wrong.
func TestVendoredChartsMatchTheirComponentVersions(t *testing.T) {
	root := filepath.Join("..", "..")
	cfg, err := LoadBuildConfig(filepath.Join(root, "release", "components.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	charts := map[string]bool{}
	for _, component := range unitsOf(cfg) {
		if component.Chart == "" {
			continue
		}
		charts[component.Name] = true
		chart := vendoredChart(t, filepath.Join(root, component.Chart))
		if chart.Version != component.Version {
			t.Errorf("component %s pins version %q, but %s is chart version %q", component.Name, component.Version, component.Chart, chart.Version)
		}
	}
	for _, name := range []string{"fabric", "kata", "descheduler"} {
		if !charts[name] {
			t.Errorf("the chart of %s was not checked", name)
		}
	}
}

// The version of an addon is what an admin chooses. It must name what the
// addon installs.
func TestEveryReleaseAddonIsVersionedByItsUpstreamMinorLine(t *testing.T) {
	cfg, err := LoadBuildConfig(filepath.Join("..", "..", "release", "components.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	bundle, _ := buildRealConfig(t, cfg)
	for _, component := range cfg.Components {
		// build installs nothing. registry and saxess are on or off, without a version choice.
		if !component.Addon || component.Name == "build" || component.Name == "registry" || component.Name == "saxess" {
			continue
		}
		if len(component.Versions) == 0 {
			t.Errorf("addon %s has no version", component.Name)
			continue
		}
		newest := component.Versions[len(component.Versions)-1]
		upstream := newest.Parts[0].Version
		for _, image := range ImagesOf([]Group{{Objects: bundle.Addons[component.Name][newest.Version]}}) {
			if _, tag, found := strings.Cut(image[strings.LastIndexByte(image, '/')+1:], component.Name+":"); found && upstream == "" {
				upstream = tag
			}
		}
		if !strings.HasPrefix(strings.TrimPrefix(upstream, "v"), newest.Version+".") {
			t.Errorf("addon %s version %s installs %q", component.Name, newest.Version, upstream)
		}
	}
}

func TestVendoredFabricChartMatchesThePinnedImage(t *testing.T) {
	root := filepath.Join("..", "..")
	raw, err := os.ReadFile(filepath.Join(root, "release", "values", "fabric.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	chart := vendoredChart(t, filepath.Join(root, "charts", "fabric"))
	// hack/use-fabric.sh pins the image of one Fabric commit, which names no version.
	// hack/check-release.sh keeps it out of a release.
	version := chart.AppVersion
	if !fabricDevPin.Match(raw) {
		image, err := FabricImageFromValues(raw)
		if err != nil {
			t.Fatal(err)
		}
		tagged, _, _ := strings.Cut(image, "@")
		version = tagged[strings.LastIndexByte(tagged, ':')+1:]
	}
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
