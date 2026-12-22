package release

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

func undescribed(path string, schema apiextensionsv1.JSONSchemaProps) []string {
	var out []string
	for name, property := range schema.Properties {
		at := path + "." + name
		if property.Description == "" && at != ".apiVersion" && at != ".kind" && at != ".metadata" {
			out = append(out, at)
		}
		out = append(out, undescribed(at, property)...)
	}
	if schema.Items != nil && schema.Items.Schema != nil {
		out = append(out, undescribed(path+"[]", *schema.Items.Schema)...)
	}
	if schema.AdditionalProperties != nil && schema.AdditionalProperties.Schema != nil {
		out = append(out, undescribed(path+"{}", *schema.AdditionalProperties.Schema)...)
	}
	return out
}

func TestCustomResourcesReadWellWithKubectl(t *testing.T) {
	files, err := filepath.Glob("../../manifests/00-crds/bedrock.cloudyfolks.io_*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no CRDs: %v", err)
	}
	taken := map[string]string{"vm": "KubeVirt", "vms": "KubeVirt", "sg": "Fabric", "subnet": "Fabric", "vpc": "Fabric", "ip": "Fabric", "vip": "Fabric", "vs": "VolumeSnapshot of CSI"}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		kind := crd.Spec.Names.Kind
		for _, short := range crd.Spec.Names.ShortNames {
			if owner, ok := taken[short]; ok {
				t.Errorf("%s: short name %q is already used by %s", kind, short, owner)
			}
			taken[short] = kind
		}
		for _, version := range crd.Spec.Versions {
			schema := *version.Schema.OpenAPIV3Schema
			missing := undescribed("", schema)
			slices.Sort(missing)
			if len(missing) > 0 {
				t.Errorf("%s: kubectl explain has no description for %s", kind, fmt.Sprint(missing))
			}
			if schema.Description == "" {
				t.Errorf("%s: kubectl explain has no description of the kind", kind)
			}
			columns := version.AdditionalPrinterColumns
			if len(columns) > 0 && !slices.ContainsFunc(columns, func(c apiextensionsv1.CustomResourceColumnDefinition) bool { return c.Name == "Age" }) {
				t.Errorf("%s: its columns drop the age", kind)
			}
		}
	}
}
