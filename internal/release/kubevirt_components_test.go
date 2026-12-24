package release

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func kubevirtPart(t *testing.T, name string) ComponentConfig {
	t.Helper()
	versions := componentNamed(t, "kubevirt").Versions
	if len(versions) != 1 || versions[0].Version != "1.9" {
		t.Fatalf("kubevirt versions %+v", versions)
	}
	for _, part := range versions[0].Parts {
		if part.Name == name {
			return part
		}
	}
	t.Fatalf("no part %s", name)
	return ComponentConfig{}
}

// A first installation applies the core groups before the addon kubevirt, so
// nothing of them may live in a namespace of the addon or be one of its
// objects. The CRDs of the three operators stay core: the operator renders
// KubeVirt and CDI, and the CRDs stay when the addon objects are gone.
func TestNothingOfTheCoreGroupsNeedsTheKubeVirtAddon(t *testing.T) {
	cfg, err := LoadBuildConfig(filepath.Join("..", "..", "release", "components.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	bundle, _ := buildRealConfig(t, cfg)
	var crds []string
	for _, group := range bundle.Groups {
		for _, obj := range group.Objects {
			apiGroup := obj.GroupVersionKind().Group
			if slices.Contains([]string{"kubevirt", "cdi", "aaq"}, obj.GetNamespace()) || apiGroup == "kubevirt.io" || strings.HasSuffix(apiGroup, ".kubevirt.io") {
				t.Errorf("group %s holds %s %s/%s", group.Name, obj.GetKind(), obj.GetNamespace(), obj.GetName())
			}
			if group.Name == "crds" && strings.HasSuffix(obj.GetName(), "kubevirt.io") {
				crds = append(crds, obj.GetName())
			}
		}
	}
	slices.Sort(crds)
	if want := []string{"aaqs.aaq.kubevirt.io", "cdis.cdi.kubevirt.io", "kubevirts.kubevirt.io"}; !slices.Equal(crds, want) {
		t.Errorf("operator CRDs %v", crds)
	}
}

// The addon applies its objects in this order: a namespace before what is in
// it, and the AAQ object after its operator.
func TestTheKubeVirtAddonAppliesNamespacesAndOperatorsFirst(t *testing.T) {
	bundle, _ := buildReal(t, "kubevirt")
	objects := bundle.Addons["kubevirt"]["1.9"]
	namespaces := map[string]bool{}
	var operators []string
	aaq := false
	for _, obj := range objects {
		switch {
		case obj.GetKind() == "CustomResourceDefinition":
			t.Errorf("the addon holds the CRD %s", obj.GetName())
		case obj.GetKind() == "Namespace":
			namespaces[obj.GetName()] = true
		case obj.GetNamespace() != "" && !namespaces[obj.GetNamespace()]:
			t.Errorf("%s %s comes before its namespace %s", obj.GetKind(), obj.GetName(), obj.GetNamespace())
		}
		if obj.GetKind() == "Deployment" {
			operators = append(operators, obj.GetNamespace()+"/"+obj.GetName())
		}
		if obj.GetKind() == "AAQ" {
			aaq = slices.Contains(operators, "aaq/aaq-operator")
		}
	}
	if want := []string{"kubevirt/virt-operator", "cdi/cdi-operator", "aaq/aaq-operator"}; !slices.Equal(operators, want) || !aaq {
		t.Errorf("deployments %v, AAQ after its operator %v", operators, aaq)
	}
	for _, image := range append(kubevirtPart(t, "kubevirt").ExtraImages, kubevirtPart(t, "aaq").ExtraImages...) {
		if !slices.Contains(bundle.Images, image) {
			t.Errorf("the release lacks %s", image)
		}
	}
}
