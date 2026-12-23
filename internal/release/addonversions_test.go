package release

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const versionedBedrockImage = "ghcr.io/cloudyfolks-io/bedrock:v9.9.9"

// versionedTree has two versions of the add-on demo. The newer one moves its
// CRD to the crds group.
func versionedTree(t *testing.T) (BuildConfig, string) {
	t.Helper()
	crd := "apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  name: widgets.example.com\n---\n"
	deployment := func(name, image string) string {
		return "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: " + name + "\nspec:\n  template:\n    spec:\n      containers:\n        - name: app\n          image: " + image + "\n"
	}
	root := writeTree(t, map[string]string{
		"core/base.yaml":      "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: base\n",
		"old/10-app.yaml":     crd + deployment("demo", "quay.io/example/demo:1.0.3"),
		"new/10-app.yaml":     crd + deployment("demo", "quay.io/example/demo:1.1.0"),
		"new-sidecar/10.yaml": deployment("sidecar", versionedBedrockImage),
	})
	return BuildConfig{K0sVersion: "v1.36.3+k0s.0", Components: []ComponentConfig{
		{Name: "crds", Order: 0},
		{Name: "base", Order: 90, Dirs: []string{"core"}},
		{Name: "demo", Addon: true, Versions: []AddonVersionConfig{
			{Version: "1.0", Parts: []ComponentConfig{{Name: "demo", Version: "v1.0.3", Dirs: []string{"old"}, ExtraImages: []string{"quay.io/example/extra:1.0"}}}},
			{Version: "1.1", From: []string{"1.0"}, Parts: []ComponentConfig{
				{Name: "demo", Version: "v1.1.0", Dirs: []string{"new"}, CRDsToGroup: "crds"},
				{Name: "sidecar", Dirs: []string{"new-sidecar"}, KeepTags: true, ExtraImages: []string{"quay.io/example/extra:1.1"}},
			}},
		}},
	}}, root
}

func buildVersioned(t *testing.T, edit func(*BuildOptions)) (Bundle, string) {
	t.Helper()
	cfg, root := versionedTree(t)
	out := t.TempDir()
	opts := BuildOptions{Version: "v9.9.9", Image: versionedBedrockImage, Out: out, Helm: "helm", Root: root, CacheDir: t.TempDir()}
	if edit != nil {
		edit(&opts)
	}
	if err := Build(cfg, opts); err != nil {
		t.Fatal(err)
	}
	bundle, err := Load(os.DirFS(out))
	if err != nil {
		t.Fatal(err)
	}
	return bundle, out
}

func objectIDs(objects []*unstructured.Unstructured) []string {
	var ids []string
	for _, obj := range objects {
		ids = append(ids, obj.GetKind()+"/"+obj.GetName())
	}
	return ids
}

func TestBuildWritesOneDirectoryPerAddonVersion(t *testing.T) {
	bundle, out := buildVersioned(t, nil)
	for _, file := range []string{"1.0/00-demo.yaml", "1.1/00-demo.yaml", "1.1/01-sidecar.yaml"} {
		if _, err := os.Stat(filepath.Join(out, "manifests", "addons", "demo", filepath.FromSlash(file))); err != nil {
			t.Error(err)
		}
	}
	if got := bundle.AddonVersions("demo"); len(got) != 2 || got[0].Version != "1.0" || got[1].Version != "1.1" {
		t.Fatalf("versions %v", got)
	}
	if got := objectIDs(bundle.Addons["demo"]["1.0"]); !slices.Equal(got, []string{"Deployment/demo"}) {
		t.Errorf("1.0 holds %v", got)
	}
	if got := objectIDs(bundle.Addons["demo"]["1.1"]); !slices.Equal(got, []string{"Deployment/demo", "Deployment/sidecar"}) {
		t.Errorf("1.1 holds %v", got)
	}
	for _, obj := range bundle.AddonObjects("demo") {
		if obj.GetLabels()[ComponentLabel] != "demo" {
			t.Errorf("%s component label %q", obj.GetName(), obj.GetLabels()[ComponentLabel])
		}
	}
	if got := objectIDs(bundle.Groups[0].Objects); bundle.Groups[0].Name != "crds" || !slices.Equal(got, []string{"CustomResourceDefinition/widgets.example.com"}) {
		t.Errorf("the crds group holds %v", got)
	}
}

func TestBuildListsTheAddonVersionsInTheRelease(t *testing.T) {
	bundle, _ := buildVersioned(t, nil)
	if len(bundle.Spec.Addons) != 1 || bundle.Spec.Addons[0].Name != "demo" || len(bundle.Spec.Addons[0].Versions) != 2 {
		t.Fatalf("addons %+v", bundle.Spec.Addons)
	}
	newest := bundle.Spec.Addons[0].Versions[1]
	if newest.Version != "1.1" || !slices.Equal(newest.From, []string{"1.0"}) || len(newest.Parts) != 2 {
		t.Fatalf("version %+v", newest)
	}
	if newest.Parts[0].Name != "demo" || newest.Parts[0].Version != "v1.1.0" || newest.Parts[0].Image != "quay.io/example/demo:1.1.0" {
		t.Errorf("part %+v", newest.Parts[0])
	}
	if newest.Parts[1].Name != "sidecar" || newest.Parts[1].Version != "v9.9.9" || newest.Parts[1].Image != versionedBedrockImage {
		t.Errorf("part %+v", newest.Parts[1])
	}
	for _, component := range bundle.Spec.Components {
		// The component of an addon shows the version of its first part and the
		// first of its images, as an addon without versions does.
		if component.Name == "demo" && (component.Version != "v1.1.0" || component.Image != versionedBedrockImage) {
			t.Errorf("component %+v", component)
		}
	}
	if !Includes(bundle, "demo") {
		t.Error("the release does not list the add-on as a component")
	}
}

func TestBuildListsTheImagesOfEveryAddonVersion(t *testing.T) {
	bundle, _ := buildVersioned(t, nil)
	for _, image := range []string{"quay.io/example/demo:1.0.3", "quay.io/example/demo:1.1.0", "quay.io/example/extra:1.0", "quay.io/example/extra:1.1"} {
		if !slices.Contains(bundle.Images, image) || !slices.Contains(bundle.Spec.Images, image) {
			t.Errorf("image %s is missing from %v", image, bundle.Images)
		}
	}
}

func TestBuildPinsEveryAddonVersionAndKeepsTagsPerPart(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	bundle, _ := buildVersioned(t, func(opts *BuildOptions) {
		opts.Image = "localhost:5000/bedrock:dev"
		opts.PinDigests = true
		opts.Resolve = func(context.Context, string) (string, error) { return digest, nil }
	})
	for _, image := range []string{"quay.io/example/demo:1.0.3", "quay.io/example/demo:1.1.0", "quay.io/example/extra:1.0", "quay.io/example/extra:1.1"} {
		if !slices.Contains(bundle.Images, image+"@"+digest) {
			t.Errorf("image %s is not listed pinned: %v", image, bundle.Images)
		}
	}
	image := func(version, name string) string {
		containers, _, _ := unstructured.NestedSlice(objectNamed(bundle.Addons["demo"][version], "Deployment", name).Object, "spec", "template", "spec", "containers")
		return containers[0].(map[string]any)["image"].(string)
	}
	if got := image("1.0", "demo"); got != "quay.io/example/demo:1.0.3@"+digest {
		t.Errorf("1.0 image %q", got)
	}
	if got := image("1.1", "sidecar"); got != "localhost:5000/bedrock:dev" {
		t.Errorf("a part with keepTags was rewritten: %q", got)
	}
}

func TestWithRunningImageRewritesEveryAddonVersion(t *testing.T) {
	bundle, _ := buildVersioned(t, nil)
	running := versionedBedrockImage + "@sha256:" + strings.Repeat("b", 64)
	pinned, err := WithRunningImage(bundle, running)
	if err != nil {
		t.Fatal(err)
	}
	if got := ImagesOf(addonGroups(pinned.Addons)); !slices.Contains(got, running) || slices.Contains(got, versionedBedrockImage) {
		t.Fatalf("images %v", got)
	}
	if slices.Contains(ImagesOf(addonGroups(bundle.Addons)), running) {
		t.Error("the input bundle was changed")
	}
}

func TestLoadBuildConfigRefusesABadAddonCatalog(t *testing.T) {
	part := "          - {name: demo, dirs: [a]}\n"
	version := func(number, extra string) string {
		return "      - version: \"" + number + "\"\n" + extra + "        parts:\n" + part
	}
	catalog := func(versions ...string) string {
		return "  - name: demo\n    addon: true\n    versions:\n" + strings.Join(versions, "")
	}
	cases := map[string]struct{ component, want string }{
		"versions on a core group": {"  - name: demo\n    order: 10\n    versions:\n" + version("1.0", ""), "only an addon"},
		"own chart":                {catalog(version("1.0", "")) + "    chart: charts/demo\n", "in its parts"},
		"own dirs":                 {catalog(version("1.0", "")) + "    dirs: [a]\n", "in its parts"},
		"own images":               {catalog(version("1.0", "")) + "    extraImages: [a:1]\n", "in its parts"},
		"a patch version":          {catalog(version("1.0.1", "")), "minor line"},
		"a tag as version":         {catalog(version("v1.0", "")), "minor line"},
		"descending":               {catalog(version("1.10", ""), version("1.9", "")), "ascending"},
		"listed twice":             {catalog(version("1.0", ""), version("1.0", "")), "ascending"},
		"from a newer version":     {catalog(version("1.0", "        from: [\"1.1\"]\n")), "from"},
		"from itself":              {catalog(version("1.0", "        from: [\"1.0\"]\n")), "from"},
		"older moves CRDs": {catalog("      - version: \"1.0\"\n        parts:\n          - {name: demo, dirs: [a], crdsToGroup: crds}\n",
			version("1.1", "")), "only the newest version"},
		"no parts":        {catalog("      - version: \"1.0\"\n"), "no parts"},
		"part twice":      {catalog("      - version: \"1.0\"\n        parts:\n" + part + part), "twice"},
		"part with order": {catalog("      - version: \"1.0\"\n        parts:\n          - {name: demo, order: 1}\n"), "part"},
		"part with addon": {catalog("      - version: \"1.0\"\n        parts:\n          - {name: demo, addon: true}\n"), "part"},
		"part bad name":   {catalog("      - version: \"1.0\"\n        parts:\n          - {name: ../demo}\n"), "part"},
		"four versions":   {catalog(version("1.0", ""), version("1.1", ""), version("1.2", ""), version("1.3", "")), "at most three"},
		// YAML reads these as the numbers 1.2 and 2.
		"unquoted version": {catalog("      - version: 1.20\n        parts:\n" + part), "quotes"},
		"unquoted major":   {catalog("      - version: 2.0\n        parts:\n" + part), "quotes"},
		"unquoted from":    {catalog(version("1.3", "        from: [1.20]\n")), "quotes"},
	}
	for name, tc := range cases {
		path := filepath.Join(t.TempDir(), "components.yaml")
		if err := os.WriteFile(path, []byte("k0sVersion: v1\ncomponents:\n"+tc.component), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadBuildConfig(path); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want %q", name, err, tc.want)
		}
	}
}

func TestLoadBuildConfigAcceptsASecondAddonVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "components.yaml")
	config := "k0sVersion: v1\ncomponents:\n  - name: demo\n    addon: true\n    versions:\n" +
		"      - version: \"1.0\"\n        parts:\n          - {name: demo, dirs: [a]}\n" +
		"      - version: \"1.1\"\n        from: [\"1.0\"]\n        parts:\n          - {name: demo, dirs: [b]}\n"
	if err := os.WriteFile(path, []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadBuildConfig(path); err != nil {
		t.Fatal(err)
	}
}

func TestLoadSpecIgnoresFieldsOfANewerRelease(t *testing.T) {
	tree := addonTree()
	tree["release.yaml"].Data = []byte("version: v0.0.2\nsomethingNew: true\n")
	spec, err := LoadSpec(tree)
	if err != nil || spec.Version != "v0.0.2" {
		t.Fatalf("spec %+v: %v", spec, err)
	}
}

func TestLoadFailsForAListedAddonVersionWithoutManifests(t *testing.T) {
	tree := addonTree()
	tree["release.yaml"].Data = []byte("version: v0.0.1\naddons:\n  - name: demo\n    versions:\n      - version: \"1.0\"\n")
	if _, err := Load(tree); err == nil {
		t.Fatal("expected an error for the missing version directory")
	}
}
