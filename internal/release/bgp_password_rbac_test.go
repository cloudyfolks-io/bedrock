package release

import (
	"io/fs"
	"os"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// bgpConfReaders may read the Fabric BgpConf, whose spec.password is the
// plain TCP-MD5 password of the BGP peers. Fabric's own roles (system:ovn,
// system:fabric-frr) come from the Fabric chart; cluster-admin is built in.
var bgpConfReaders = []string{"ClusterRole/bedrock-operator"}

// P7: reading bgp-confs is reading the BGP password, so no role that
// Bedrock ships may grant it beyond the operator.
func TestOnlyTheOperatorMayReadTheBGPPassword(t *testing.T) {
	root := os.DirFS("../..")
	var dirs []string
	err := fs.WalkDir(root, "manifests", func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			dirs = append(dirs, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, dir := range dirs {
		objects, err := loadObjects(root, dir, "rbac")
		if err != nil {
			t.Fatal(err)
		}
		for _, object := range objects {
			if object.GetKind() != "ClusterRole" && object.GetKind() != "Role" {
				continue
			}
			checked++
			id := object.GetKind() + "/" + object.GetName()
			if readsBGPConfs(object) && !slices.Contains(bgpConfReaders, id) {
				t.Errorf("%s in %s grants read access to fabric.cloudyfolks.io bgp-confs, which hold the BGP password", id, dir)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no roles found under manifests")
	}
}

func readsBGPConfs(role *unstructured.Unstructured) bool {
	rules, _, _ := unstructured.NestedSlice(role.Object, "rules")
	for _, item := range rules {
		rule, _ := item.(map[string]any)
		groups, _, _ := unstructured.NestedStringSlice(rule, "apiGroups")
		resources, _, _ := unstructured.NestedStringSlice(rule, "resources")
		verbs, _, _ := unstructured.NestedStringSlice(rule, "verbs")
		group := slices.Contains(groups, "fabric.cloudyfolks.io") || slices.Contains(groups, "*")
		resource := slices.Contains(resources, "bgp-confs") || slices.Contains(resources, "*")
		read := slices.ContainsFunc(verbs, func(v string) bool { return v == "get" || v == "list" || v == "watch" || v == "*" })
		if group && resource && read {
			return true
		}
	}
	return false
}
