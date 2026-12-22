package api

import (
	"os"
	"path/filepath"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	sigyaml "sigs.k8s.io/yaml"
)

func TestEveryCRDIsRegisteredInItsGroup(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join("..", "manifests", "00-crds", "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("CRD files: %v, %v", files, err)
	}
	served := map[string]bool{}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var crd struct {
			Spec struct {
				Group string `json:"group"`
				Names struct {
					Kind   string `json:"kind"`
					Plural string `json:"plural"`
				} `json:"names"`
			} `json:"spec"`
		}
		if err := sigyaml.Unmarshal(raw, &crd); err != nil {
			t.Fatal(err)
		}
		group, kind, plural := crd.Spec.Group, crd.Spec.Names.Kind, crd.Spec.Names.Plural
		served[group] = true
		if !Serves(group) {
			t.Errorf("%s: group %q is not listed", kind, group)
		}
		if got := GroupVersionOf(kind); got.Group != group || !scheme.Recognizes(got.WithKind(kind)) {
			t.Errorf("%s: the scheme holds it in %q, the CRD in %q", kind, got.Group, group)
		}
		if got := GroupVersionOfResource(plural + "/status"); got.Group != group {
			t.Errorf("%s: group %q, want %q", plural, got.Group, group)
		}
	}
	for _, group := range Groups() {
		if !served[group] {
			t.Errorf("no CRD in %s", group)
		}
	}
}

func TestUnknownNamesHaveNoGroup(t *testing.T) {
	if !GroupVersionOf("Deployment").Empty() || !GroupVersionOfResource("deployments").Empty() || Serves("apps") {
		t.Fatal("a kind of another group is taken for one of Bedrock")
	}
}
