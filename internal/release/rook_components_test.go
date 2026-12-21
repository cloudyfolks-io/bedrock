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
	rook := componentNamed(t, "rook")
	if rook.Version != "1.21.0" || chartVersion(t, rook.Chart) != rook.Version {
		t.Errorf("rook version %q, chart %q", rook.Version, chartVersion(t, rook.Chart))
	}
	if rook.Image != "quay.io/ceph/ceph:v20.2.4" {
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
	csi := componentNamed(t, "rook-csi")
	if csi.Version != "1.1.0" || chartVersion(t, csi.Chart) != csi.Version {
		t.Errorf("rook-csi version %q, chart %q", csi.Version, chartVersion(t, csi.Chart))
	}
}

// The ceph-csi image is set in three places that must agree: the image set
// ConfigMap that Rook renders from release/values/rook.yaml (what the
// ceph-csi-operator runs), the image list of the bundle (what an offline
// install has), and the annotation on the node plugin defaults of the
// OperatorConfig. ceph-csi-operator v1.1.0 does not watch the ConfigMap, so
// only the changed OperatorConfig makes an upgrade roll both Drivers onto a
// new image.
func TestRookRendersTheBundledCephCSIImageAndRollsTheDriversOnAChange(t *testing.T) {
	bundle, _ := buildReal(t, "rook", "rook-csi")
	image := ""
	for _, extra := range componentNamed(t, "rook").ExtraImages {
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
	for _, group := range bundle.Groups {
		for _, obj := range group.Objects {
			switch {
			case obj.GetKind() == "ConfigMap" && obj.GetName() == "rook-csi-operator-image-set-configmap":
				imageSet = obj
			case obj.GetKind() == "OperatorConfig":
				operatorConfig = obj
			}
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
	for _, group := range bundle.Groups {
		for _, obj := range group.Objects {
			if obj.GetKind() != "Driver" {
				continue
			}
			// a Driver's own annotations would replace the defaults
			if own, found, _ := unstructured.NestedMap(obj.Object, "spec", "nodePlugin", "annotations"); found {
				t.Errorf("Driver %s sets nodePlugin annotations %v", obj.GetName(), own)
			}
		}
	}
}

// Plan issue 34 (round 7 O1): when a Driver is applied before the
// OperatorConfig, ceph-csi-operator renders the plugins with its built-in
// ceph-csi image for a few seconds. The image set ConfigMap is applied in an
// earlier group (rook) and the OperatorConfig before every Driver of its
// group; the applier applies the objects of a group in this order.
func TestRookCSIAppliesTheOperatorConfigBeforeTheDrivers(t *testing.T) {
	bundle, _ := buildReal(t, "rook", "rook-csi")
	imageSetGroup, operatorConfigAt, drivers := -1, -1, 0
	for g, group := range bundle.Groups {
		for i, obj := range group.Objects {
			switch {
			case obj.GetKind() == "ConfigMap" && obj.GetName() == "rook-csi-operator-image-set-configmap":
				imageSetGroup = g
			case obj.GetKind() == "OperatorConfig":
				if group.Name != "rook-csi" {
					t.Fatalf("OperatorConfig in group %s", group.Name)
				}
				operatorConfigAt = i
			case obj.GetKind() == "Driver":
				if group.Name != "rook-csi" {
					t.Fatalf("Driver %s in group %s", obj.GetName(), group.Name)
				}
				drivers++
				if operatorConfigAt < 0 {
					t.Errorf("Driver %s is applied before the OperatorConfig", obj.GetName())
				}
			}
		}
	}
	if drivers != 2 || operatorConfigAt < 0 {
		t.Fatalf("drivers %d, OperatorConfig at %d", drivers, operatorConfigAt)
	}
	if imageSetGroup < 0 || bundle.Groups[imageSetGroup].Name != "rook" {
		t.Fatalf("image set ConfigMap in group %d", imageSetGroup)
	}
	for g, group := range bundle.Groups {
		if group.Name == "rook-csi" && g <= imageSetGroup {
			t.Fatalf("group rook-csi (%d) is applied before the image set ConfigMap's group (%d)", g, imageSetGroup)
		}
	}
}

// S1-A csi-1replica: with one controller plugin replica a drain of its host
// held every attach, and so every VM migration that needs one, for about
// 3 minutes. Each Driver runs 2 replicas that prefer different hosts, with a
// budget that evicts one at a time, and csi-attacher hands its lease back
// when it stops, so the other replica does not wait for the 137 s lease.
func TestRookCSIControllerPluginsRunTwoSpreadReplicas(t *testing.T) {
	bundle, _ := buildReal(t, "rook", "rook-csi")
	var objects []*unstructured.Unstructured
	for _, group := range bundle.Groups {
		objects = append(objects, group.Objects...)
	}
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
	if !slices.Contains(componentNamed(t, "rook").ExtraImages, "registry.k8s.io/sig-storage/csi-attacher:v4.13.0") {
		t.Error("csi-attacher changed: check that it still knows ReleaseLeaderElectionOnExit")
	}
}
