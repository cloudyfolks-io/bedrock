package release

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

func componentNamed(t *testing.T, name string) ComponentConfig {
	t.Helper()
	cfg, err := LoadBuildConfig(filepath.Join("..", "..", "release", "components.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, component := range cfg.Components {
		if component.Name == name {
			return component
		}
	}
	t.Fatalf("no %s component", name)
	return ComponentConfig{}
}

func rookPart(t *testing.T, name string) ComponentConfig {
	t.Helper()
	versions := componentNamed(t, "rook-ceph").Versions
	if len(versions) != 1 || versions[0].Version != "1.21" {
		t.Fatalf("rook-ceph versions %+v", versions)
	}
	for _, part := range versions[0].Parts {
		if part.Name == name {
			return part
		}
	}
	t.Fatalf("no part %s", name)
	return ComponentConfig{}
}

// rookObjects are the objects of the addon in the order in which it applies them.
func rookObjects(bundle Bundle) []*unstructured.Unstructured {
	return bundle.Addons["rook-ceph"]["1.21"]
}

func chartVersion(t *testing.T, chart string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", chart, "Chart.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		Version string `json:"version"`
	}
	if err := yaml.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	return meta.Version
}

func TestRookComponentMatchesTheVendoredChartAndItsImages(t *testing.T) {
	rook := rookPart(t, "rook")
	if rook.Version != "1.21.5" || chartVersion(t, rook.Chart) != rook.Version {
		t.Errorf("rook version %q, chart %q", rook.Version, chartVersion(t, rook.Chart))
	}
	if rook.Image != "ghcr.io/cloudyfolks-io/ceph:v20.2.4-bedrock.1" {
		t.Errorf("ceph image %q", rook.Image)
	}
	want := []string{
		"quay.io/cephcsi/cephcsi:v3.18.2",
		"registry.k8s.io/sig-storage/csi-node-driver-registrar:v2.18.0",
		"registry.k8s.io/sig-storage/csi-provisioner:v6.3.0",
		"registry.k8s.io/sig-storage/csi-snapshotter:v8.6.0",
		"registry.k8s.io/sig-storage/csi-attacher:v4.13.0",
		"registry.k8s.io/sig-storage/csi-resizer:v2.2.1",
	}
	if !reflect.DeepEqual(rook.ExtraImages, want) {
		t.Errorf("extra images %v", rook.ExtraImages)
	}
}

func TestRookCSIComponentMatchesTheVendoredChart(t *testing.T) {
	csi := rookPart(t, "rook-csi")
	if csi.Version != "1.1.1" || chartVersion(t, csi.Chart) != csi.Version {
		t.Errorf("rook-csi version %q, chart %q", csi.Version, chartVersion(t, csi.Chart))
	}
}

// The chart of the addon brings the images of both operators. They are those
// that deploy/examples/images.txt of Rook v1.21.5 lists.
func TestRookChartBringsTheOperatorImagesOfItsVersion(t *testing.T) {
	bundle, _ := buildReal(t, "crds", "rook-ceph")
	for _, image := range []string{"docker.io/rook/ceph:v1.21.5", "quay.io/cephcsi/ceph-csi-operator:v1.1.1"} {
		if !slices.Contains(bundle.Images, image) {
			t.Errorf("no image %s in %v", image, bundle.Images)
		}
	}
}

// The ceph-csi image is set in three places that must agree: the image set
// ConfigMap that Rook renders from release/values/rook.yaml (what the
// ceph-csi-operator runs), the image list of the bundle (what an offline
// install has), and the annotation on the node plugin defaults of the
// OperatorConfig. ceph-csi-operator v1.1.1 does not watch the ConfigMap, so
// only the changed OperatorConfig makes an upgrade roll both Drivers onto a
// new image.
func TestRookRendersTheBundledCephCSIImageAndRollsTheDriversOnAChange(t *testing.T) {
	bundle, _ := buildReal(t, "crds", "rook-ceph")
	image := ""
	for _, extra := range rookPart(t, "rook").ExtraImages {
		if strings.HasPrefix(extra, "quay.io/cephcsi/cephcsi:") {
			image = extra
		}
	}
	// v3.18.1 fails a second DeleteVolume of a deleted RBD volume with
	// "image ID is empty" (plan issue 18, ceph-csi fd616c91a in v3.18.2).
	if image != "quay.io/cephcsi/cephcsi:v3.18.2" || !slices.Contains(bundle.Images, image) {
		t.Fatalf("ceph-csi image %q, bundle images %v", image, bundle.Images)
	}
	var imageSet, operatorConfig *unstructured.Unstructured
	for _, obj := range rookObjects(bundle) {
		switch {
		case obj.GetKind() == "ConfigMap" && obj.GetName() == "rook-csi-operator-image-set-configmap":
			imageSet = obj
		case obj.GetKind() == "OperatorConfig":
			operatorConfig = obj
		}
	}
	if imageSet == nil || operatorConfig == nil {
		t.Fatalf("image set %v, OperatorConfig %v", imageSet != nil, operatorConfig != nil)
	}
	if plugin, _, _ := unstructured.NestedString(imageSet.Object, "data", "plugin"); plugin != image {
		t.Errorf("image set plugin %q, want %q", plugin, image)
	}
	if name, _, _ := unstructured.NestedString(operatorConfig.Object, "spec", "driverSpecDefaults", "imageSet", "name"); name != imageSet.GetName() {
		t.Errorf("OperatorConfig image set %q", name)
	}
	annotations, _, _ := unstructured.NestedStringMap(operatorConfig.Object, "spec", "driverSpecDefaults", "nodePlugin", "annotations")
	if annotations["bedrock.cloudyfolks.io/cephcsi-image"] != image {
		t.Errorf("nodePlugin annotations %v, want the image %q", annotations, image)
	}
	for _, obj := range rookObjects(bundle) {
		if obj.GetKind() != "Driver" {
			continue
		}
		// a Driver's own annotations would replace the defaults
		if own, found, _ := unstructured.NestedMap(obj.Object, "spec", "nodePlugin", "annotations"); found {
			t.Errorf("Driver %s sets nodePlugin annotations %v", obj.GetName(), own)
		}
	}
}

// Plan issue 34 (round 7 O1): when a Driver is applied before the
// OperatorConfig, ceph-csi-operator renders the plugins with its built-in
// ceph-csi image for a few seconds. The addon applies its objects in this
// order, so the image set ConfigMap of the part rook and the OperatorConfig
// come before every Driver.
func TestRookCSIAppliesTheOperatorConfigBeforeTheDrivers(t *testing.T) {
	bundle, _ := buildReal(t, "crds", "rook-ceph")
	imageSetAt, operatorConfigAt, drivers := -1, -1, 0
	for i, obj := range rookObjects(bundle) {
		switch {
		case obj.GetKind() == "ConfigMap" && obj.GetName() == "rook-csi-operator-image-set-configmap":
			imageSetAt = i
		case obj.GetKind() == "OperatorConfig":
			operatorConfigAt = i
		case obj.GetKind() == "Driver":
			drivers++
			if imageSetAt < 0 || operatorConfigAt < 0 {
				t.Errorf("Driver %s is applied before the image set ConfigMap or the OperatorConfig", obj.GetName())
			}
		}
	}
	if drivers != 2 {
		t.Fatalf("drivers %d", drivers)
	}
}

// S1-A csi-1replica: with one controller plugin replica a drain of its host
// held every attach, and so every VM migration that needs one, for about
// 3 minutes. Each Driver runs 2 replicas that prefer different hosts, with a
// budget that evicts one at a time, and csi-attacher hands its lease back
// when it stops, so the other replica does not wait for the 137 s lease.
func TestRookCSIControllerPluginsRunTwoSpreadReplicas(t *testing.T) {
	bundle, _ := buildReal(t, "crds", "rook-ceph")
	objects := rookObjects(bundle)
	for _, driver := range []string{"rook-ceph.rbd.csi.ceph.com", "rook-ceph.cephfs.csi.ceph.com"} {
		app := driver + "-ctrlplugin"
		obj := objectNamed(objects, "Driver", driver)
		if obj == nil {
			t.Fatalf("missing Driver %s", driver)
		}
		plugin, _, _ := unstructured.NestedMap(obj.Object, "spec", "controllerPlugin")
		if replicas, _, _ := unstructured.NestedInt64(plugin, "replicas"); replicas != 2 {
			t.Errorf("%s: controller plugin replicas %d", driver, replicas)
		}
		terms, _, _ := unstructured.NestedSlice(plugin, "affinity", "podAntiAffinity", "preferredDuringSchedulingIgnoredDuringExecution")
		if len(terms) != 1 {
			t.Fatalf("%s: anti-affinity %v", driver, plugin["affinity"])
		}
		term := terms[0].(map[string]any)
		key, _, _ := unstructured.NestedString(term, "podAffinityTerm", "topologyKey")
		selected, _, _ := unstructured.NestedString(term, "podAffinityTerm", "labelSelector", "matchLabels", "app")
		if key != "kubernetes.io/hostname" || selected != app {
			t.Errorf("%s: anti-affinity term %v", driver, term)
		}
		if _, required, _ := unstructured.NestedFieldNoCopy(plugin, "affinity", "podAntiAffinity", "requiredDuringSchedulingIgnoredDuringExecution"); required {
			t.Errorf("%s: a required anti-affinity leaves a replica Pending on a single-host cluster", driver)
		}
		args, _, _ := unstructured.NestedStringSlice(plugin, "containerExtraArgs", "csi-attacher")
		if !slices.Equal(args, []string{"--feature-gates=ReleaseLeaderElectionOnExit=true"}) {
			t.Errorf("%s: csi-attacher args %v", driver, args)
		}
		budget := objectNamed(objects, "PodDisruptionBudget", app)
		if budget == nil {
			t.Fatalf("missing PodDisruptionBudget %s", app)
		}
		maxUnavailable, _, _ := unstructured.NestedInt64(budget.Object, "spec", "maxUnavailable")
		policy, _, _ := unstructured.NestedString(budget.Object, "spec", "unhealthyPodEvictionPolicy")
		selector, _, _ := unstructured.NestedString(budget.Object, "spec", "selector", "matchLabels", "app")
		if budget.GetNamespace() != "rook-ceph" || maxUnavailable != 1 || policy != "AlwaysAllow" || selector != app {
			t.Errorf("budget %s: %v", app, budget.Object["spec"])
		}
	}
	// The feature gate was checked in csi-attacher v4.13.0, where it is
	// alpha. An unknown gate stops the attacher: check it again on a bump.
	if !slices.Contains(rookPart(t, "rook").ExtraImages, "registry.k8s.io/sig-storage/csi-attacher:v4.13.0") {
		t.Error("csi-attacher changed: check that it still knows ReleaseLeaderElectionOnExit")
	}
}

// The platform waits for storage, and nothing that is installed before the
// addon may wait for it: no core group holds a part of Rook or a claim.
func TestNothingOfTheCoreGroupsNeedsRookOrAClaim(t *testing.T) {
	cfg, err := LoadBuildConfig(filepath.Join("..", "..", "release", "components.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	bundle, _ := buildRealConfig(t, cfg)
	for _, group := range bundle.Groups {
		for _, obj := range group.Objects {
			apiGroup := obj.GroupVersionKind().Group
			if obj.GetNamespace() == "rook-ceph" || group.Name != "crds" && (apiGroup == "ceph.rook.io" || apiGroup == "csi.ceph.io") {
				t.Errorf("group %s holds %s %s of Rook", group.Name, obj.GetKind(), obj.GetName())
			}
			if obj.GetKind() == "PersistentVolumeClaim" || claims(obj) {
				t.Errorf("group %s: %s %s needs a volume before storage exists", group.Name, obj.GetKind(), obj.GetName())
			}
		}
	}
}

func claims(obj *unstructured.Unstructured) bool {
	if templates, _, _ := unstructured.NestedSlice(obj.Object, "spec", "volumeClaimTemplates"); len(templates) > 0 {
		return true
	}
	volumes, _, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "volumes")
	return slices.ContainsFunc(volumes, func(volume any) bool {
		fields, ok := volume.(map[string]any)
		return ok && fields["persistentVolumeClaim"] != nil
	})
}

// The addon holds the operators of Rook and nothing that Ceph or its data
// lives in: the CephCluster and the pools are rendered by the Bedrock
// operator, and the monitor identity is written by Rook or by init.
func TestTheRookAddonHoldsNoCephObjectAndNoIdentity(t *testing.T) {
	bundle, _ := buildReal(t, "crds", "rook-ceph")
	for _, obj := range rookObjects(bundle) {
		kind := obj.GetKind()
		if obj.GroupVersionKind().Group == "ceph.rook.io" || kind == "Secret" || kind == "CustomResourceDefinition" || kind == "StorageClass" || obj.GetName() == "rook-ceph-mon-endpoints" {
			t.Errorf("rook-ceph holds %s %s", kind, obj.GetName())
		}
	}
	found := false
	for _, group := range bundle.Groups {
		found = found || group.Name == "crds" && objectNamed(group.Objects, "CustomResourceDefinition", "cephclusters.ceph.rook.io") != nil
	}
	if !found {
		t.Error("the CephCluster CRD is not part of the core CRDs")
	}
}

// The storage envtests load the CRDs of each listed version from
// test/crds/rook/<version>: they are those of the chart of that version.
func TestRookTestCRDsAreThoseOfEachListedChart(t *testing.T) {
	bundle, _ := buildReal(t, "crds", "rook-ceph")
	var crds []*unstructured.Unstructured
	for _, group := range bundle.Groups {
		crds = append(crds, group.Objects...)
	}
	for _, version := range componentNamed(t, "rook-ceph").Versions {
		files, err := filepath.Glob(filepath.Join("..", "..", "test", "crds", "rook", version.Version, "*.yaml"))
		if err != nil || len(files) == 0 {
			t.Fatalf("version %s has no test CRDs: %v", version.Version, err)
		}
		for _, file := range files {
			raw, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]any{}
			if err := yaml.Unmarshal(raw, &want); err != nil {
				t.Fatal(err)
			}
			name, _, _ := unstructured.NestedString(want, "metadata", "name")
			chart := objectNamed(crds, "CustomResourceDefinition", name)
			if chart == nil {
				t.Errorf("%s: the chart has no %s", file, name)
				continue
			}
			got, err := yaml.Marshal(withoutDescriptions(chart.Object["spec"]))
			if err != nil {
				t.Fatal(err)
			}
			wanted, err := yaml.Marshal(withoutDescriptions(want["spec"]))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != string(wanted) {
				t.Errorf("%s differs from the CRD of the chart", file)
			}
		}
	}
}

// withoutDescriptions drops the descriptions, which the test CRDs do not keep.
func withoutDescriptions(value any) any {
	switch value := value.(type) {
	case map[string]any:
		out := map[string]any{}
		for key, field := range value {
			if _, text := field.(string); text && key == "description" {
				continue
			}
			out[key] = withoutDescriptions(field)
		}
		return out
	case []any:
		out := make([]any, len(value))
		for i, item := range value {
			out[i] = withoutDescriptions(item)
		}
		return out
	}
	return value
}
