package operator

import (
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

func TestImageUsesFindsEveryWayToNameAnImage(t *testing.T) {
	const (
		launcher = "quay.io/kubevirt/virt-launcher:v1.8.0"
		k0s      = "quay.io/k0sproject/k0s:v1.35.2-k0s.0"
		git      = "docker.io/alpine/git:v2.50.0"
		postgres = "ghcr.io/cloudnative-pg/postgresql@sha256:1111111111111111111111111111111111111111111111111111111111111111"
		cirros   = "quay.io/kubevirt/cirros-container-disk-demo:v1.8.0"
	)
	all := []string{launcher, k0s, git, postgres, cirros}
	object := func(apiVersion, kind string, fields map[string]any) unstructured.Unstructured {
		obj := unstructured.Unstructured{Object: map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": map[string]any{"name": "a", "namespace": "ns"}}}
		for key, value := range fields {
			obj.Object[key] = value
		}
		return obj
	}
	spec := func(value map[string]any) map[string]any { return map[string]any{"spec": value} }
	cases := map[string]struct {
		obj  unstructured.Unstructured
		want []string
	}{
		"a field":             {object("v1", "Pod", spec(map[string]any{"containers": []any{map[string]any{"image": launcher}}})), []string{launcher}},
		"a short name":        {object("v1", "ConfigMap", map[string]any{"data": map[string]any{"v": "alpine/git:v2.50.0"}}), []string{git}},
		"inside a document":   {object("v1", "ConfigMap", map[string]any{"data": map[string]any{"v": "kind: Pod\nimage: \"" + launcher + "\"\n"}}), []string{launcher}},
		"a URL":               {object("cdi.kubevirt.io/v1beta1", "DataVolume", spec(map[string]any{"url": "docker://" + cirros})), []string{cirros}},
		"an argument":         {object("v1", "Pod", spec(map[string]any{"args": []any{"--solver-image=" + launcher}})), []string{launcher}},
		"tag and digest":      {object("v1", "Pod", spec(map[string]any{"image": "ghcr.io/cloudnative-pg/postgresql:17.1@sha256:1111111111111111111111111111111111111111111111111111111111111111"})), []string{postgres}},
		"repository and tag":  {object("platform.cloudyfolks.io/v1alpha1", "Addon", spec(map[string]any{"values": map[string]any{"image": map[string]any{"registry": "docker.io", "repository": "alpine/git", "tag": "v2.50.0"}}})), []string{git}},
		"a tenant version":    {object("compute.cloudyfolks.io/v1alpha1", "KubernetesCluster", spec(map[string]any{"version": "v1.35.2+k0s.0"})), []string{k0s}},
		"allowed versions":    {object("platform.cloudyfolks.io/v1alpha1", "Setting", spec(map[string]any{"value": "v1.35.2+k0s.0 v1.36.3+k0s.1"})), []string{k0s}},
		"one per line":        {object("platform.cloudyfolks.io/v1alpha1", "Setting", spec(map[string]any{"value": "v1.36.3+k0s.1\nv1.35.2+k0s.0\n"})), []string{k0s}},
		"a bare k0smotron":    {object("k0smotron.io/v1beta2", "Cluster", spec(map[string]any{"version": "v1.35.2"})), []string{k0s}},
		"an operator version": {object("kubevirt.io/v1", "KubeVirt", map[string]any{"status": map[string]any{"observedKubeVirtVersion": "v1.8.0"}}), []string{cirros, launcher}},
		"another version":     {object("example.io/v1", "Widget", spec(map[string]any{"version": "v1.8.0"})), nil},
		"another image":       {object("v1", "Pod", spec(map[string]any{"image": "registry.example.com/virt-launcher:v1.8.0"})), nil},
	}
	for name, c := range cases {
		user := c.obj.GetKind()
		if group := c.obj.GroupVersionKind().Group; group != "" {
			user += "." + group
		}
		uses := newImageUses(all)
		uses.add(c.obj)
		removable, kept := uses.answer()
		var got []string
		for _, image := range kept {
			got = append(got, image.Image)
			if !slices.Equal(image.UsedBy, []string{user + " ns/a"}) {
				t.Errorf("%s: used by %v", name, image.UsedBy)
			}
		}
		slices.Sort(c.want)
		if !slices.Equal(got, c.want) || len(removable) != len(all)-len(c.want) {
			t.Errorf("%s: kept %v removable %v, want kept %v", name, got, removable, c.want)
		}
	}
}

func TestImageUsesNamesOnlyAFewUsers(t *testing.T) {
	uses := newImageUses([]string{"quay.io/a/b:1"})
	for _, name := range []string{"a", "b", "c", "d", "e", "f"} {
		uses.add(unstructured.Unstructured{Object: map[string]any{"apiVersion": computev1.GroupVersion.String(), "kind": "Container", "metadata": map[string]any{"name": name}, "spec": map[string]any{"image": "quay.io/a/b:1"}}})
	}
	_, kept := uses.answer()
	if len(kept) != 1 || len(kept[0].UsedBy) != maxImageUsers || kept[0].UsedBy[0] != "Container.compute.cloudyfolks.io a" {
		t.Fatalf("%+v", kept)
	}
}

func TestImageUsesKeepsEveryK0sImageWhileAnyVersionIsAllowed(t *testing.T) {
	const (
		tagged = "quay.io/k0sproject/k0s:v1.34.1-k0s.0"
		digest = "quay.io/k0sproject/k0s@sha256:1111111111111111111111111111111111111111111111111111111111111111"
		other  = "quay.io/k0sproject/etcd:v3.6.0"
	)
	uses := newImageUses([]string{tagged, digest, other})
	uses.add(unstructured.Unstructured{Object: map[string]any{"apiVersion": platformv1.GroupVersion.String(), "kind": "Setting", "metadata": map[string]any{"name": "clusters.versions"}, "spec": map[string]any{"value": " any\n"}}})
	removable, kept := uses.answer()
	if len(kept) != 2 || !slices.Equal(removable, []string{other}) {
		t.Fatalf("kept %+v removable %v", kept, removable)
	}
}
