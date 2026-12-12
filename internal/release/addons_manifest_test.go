package release

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func buildReal(t *testing.T, names ...string) (Bundle, string) {
	t.Helper()
	return buildRealWithValues(t, names[0], "", names[1:]...)
}

func buildRealWithValues(t *testing.T, name, values string, more ...string) (Bundle, string) {
	t.Helper()
	names := append([]string{name}, more...)
	cfg, err := LoadBuildConfig(filepath.Join("..", "..", "release", "components.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	selected := cfg.Components[:0:0]
	for _, component := range cfg.Components {
		if slices.Contains(names, component.Name) || component.Name == "crds" {
			if values != "" && component.Name == name {
				component.Values = values
			}
			selected = append(selected, component)
		}
	}
	cfg.Components = selected
	return buildRealConfig(t, cfg)
}

func buildRealConfig(t *testing.T, cfg BuildConfig) (Bundle, string) {
	t.Helper()
	out := t.TempDir()
	opts := BuildOptions{Version: "v9.9.9", Image: "ghcr.io/cloudyfolks-io/bedrock:v9.9.9", Out: out, Helm: "helm", Root: filepath.Join("..", ".."), CacheDir: t.TempDir()}
	if err := Build(cfg, opts); err != nil {
		t.Fatal(err)
	}
	bundle, err := Load(os.DirFS(out))
	if err != nil {
		t.Fatal(err)
	}
	return bundle, out
}

func objectNamed(objects []*unstructured.Unstructured, kind, name string) *unstructured.Unstructured {
	for _, obj := range objects {
		if obj.GetKind() == kind && obj.GetName() == name {
			return obj
		}
	}
	return nil
}

func TestKataComponentRendersTheDaemonSetAndRuntimeClasses(t *testing.T) {
	bundle, _ := buildReal(t, "kata")
	objects := bundle.Addons["kata"]
	want := map[string]string{
		"ServiceAccount":     "kata-deploy-sa",
		"ConfigMap":          "kata-kata-deploy-state",
		"ClusterRole":        "kata-deploy-role",
		"ClusterRoleBinding": "kata-deploy-rb",
		"DaemonSet":          "kata-deploy",
	}
	for kind, name := range want {
		if objectNamed(objects, kind, name) == nil {
			t.Errorf("missing %s %s", kind, name)
		}
	}
	for _, name := range []string{"kata-qemu", "kata"} {
		class := objectNamed(objects, "RuntimeClass", name)
		if class == nil {
			t.Fatalf("missing RuntimeClass %s", name)
		}
		if handler, _, _ := unstructured.NestedString(class.Object, "handler"); handler != "kata-qemu" {
			t.Errorf("RuntimeClass %s handler %q", name, handler)
		}
	}
	if len(objects) != 8 {
		t.Fatalf("kinds %v", kinds(objects))
	}
	daemonSet := objectNamed(objects, "DaemonSet", "kata-deploy")
	if daemonSet.GetNamespace() != "kube-system" {
		t.Errorf("namespace %q", daemonSet.GetNamespace())
	}
	selector, _, _ := unstructured.NestedStringMap(daemonSet.Object, "spec", "template", "spec", "nodeSelector")
	if selector["bedrock.cloudyfolks.io/kvm"] != "true" {
		t.Errorf("nodeSelector %v", selector)
	}
	containers, _, _ := unstructured.NestedSlice(daemonSet.Object, "spec", "template", "spec", "containers")
	container := containers[0].(map[string]any)
	if container["imagePullPolicy"] != "IfNotPresent" {
		t.Errorf("imagePullPolicy %v", container["imagePullPolicy"])
	}
	distribution := ""
	for _, env := range container["env"].([]any) {
		if entry := env.(map[string]any); entry["name"] == "K8S_DISTRIBUTION" {
			distribution, _ = entry["value"].(string)
		}
	}
	if distribution != "k0s" {
		t.Errorf("K8S_DISTRIBUTION %q", distribution)
	}
}

func TestKataComponentTunesTheRuntime(t *testing.T) {
	bundle, _ := buildReal(t, "kata")
	objects := bundle.Addons["kata"]
	for _, name := range []string{"kata-qemu", "kata"} {
		class := objectNamed(objects, "RuntimeClass", name)
		if class == nil {
			t.Fatalf("missing RuntimeClass %s", name)
		}
		overhead, _, _ := unstructured.NestedStringMap(class.Object, "overhead", "podFixed")
		if overhead["memory"] != "512Mi" || overhead["cpu"] != "250m" {
			t.Errorf("RuntimeClass %s overhead %v", name, overhead)
		}
	}
	config := objectNamed(objects, "ConfigMap", "kata-deploy-custom-configs")
	if config == nil {
		t.Fatalf("missing the drop-in ConfigMap: %v", kinds(objects))
	}
	dropIn, _, _ := unstructured.NestedString(config.Object, "data", "dropin-qemu.toml")
	for _, line := range []string{
		"[hypervisor.qemu]",
		"default_memory = 512",
		`virtio_fs_extra_args = ["--thread-pool-size=1", "--announce-submounts", "--xattr"]`,
		"[agent.kata]\ndial_timeout = 90",
	} {
		if !strings.Contains(dropIn, line) {
			t.Errorf("drop-in does not hold %q: %s", line, dropIn)
		}
	}
}

func TestKataComponentHasNoHooksAndNoNamespace(t *testing.T) {
	bundle, _ := buildReal(t, "kata")
	for _, obj := range bundle.Addons["kata"] {
		if obj.GetKind() == "Namespace" {
			t.Errorf("namespace %s", obj.GetName())
		}
		for key := range obj.GetAnnotations() {
			if strings.HasPrefix(key, "helm.sh/hook") {
				t.Errorf("%s %s has %s", obj.GetKind(), obj.GetName(), key)
			}
		}
	}
}

func TestKataImageIsInTheImageList(t *testing.T) {
	bundle, out := buildReal(t, "kata")
	raw, err := os.ReadFile(filepath.Join(out, "images.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !contains(string(raw), "quay.io/kata-containers/kata-deploy:4.2.0") || !slices.Contains(bundle.Images, "quay.io/kata-containers/kata-deploy:4.2.0") {
		t.Fatalf("images %v", bundle.Images)
	}
}

func TestClustersAddonShipsTheK0smotronOperator(t *testing.T) {
	bundle, out := buildReal(t, "clusters")
	objects := bundle.Addons["clusters"]
	for kind, name := range map[string]string{
		"Namespace": "k0smotron", "Deployment": "k0smotron-controller-manager", "ServiceAccount": "k0smotron-controller-manager",
		"Certificate": "k0smotron-serving-cert", "MutatingWebhookConfiguration": "k0smotron-mutating-webhook-configuration",
		"ValidatingWebhookConfiguration": "k0smotron-validating-webhook-configuration",
	} {
		if objectNamed(objects, kind, name) == nil {
			t.Errorf("missing %s %s: %v", kind, name, kinds(objects))
		}
	}
	for _, obj := range objects {
		if obj.GetKind() == "CustomResourceDefinition" {
			t.Errorf("CRD %s stays in the addon group", obj.GetName())
		}
	}
	crds := 0
	for _, group := range bundle.Groups {
		for _, obj := range group.Objects {
			if group.Name == "crds" && obj.GetKind() == "CustomResourceDefinition" && strings.HasSuffix(obj.GetName(), ".k0smotron.io") {
				crds++
			}
		}
	}
	if crds != 2 {
		t.Errorf("k0smotron.io CRDs in the crds group: %d", crds)
	}
	raw, err := os.ReadFile(filepath.Join(out, "images.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, image := range []string{"quay.io/k0sproject/k0smotron:v2.1.0", "quay.io/k0sproject/k0s:v1.36.3-k0s.1", "quay.io/k0sproject/etcd:v3.7.1"} {
		if !strings.Contains(string(raw), image) || !slices.Contains(bundle.Images, image) {
			t.Errorf("image %s is not listed", image)
		}
	}
}

func TestDeschedulerComponentRendersTheLegacyPolicy(t *testing.T) {
	bundle, _ := buildReal(t, "descheduler")
	objects := bundle.Addons["descheduler"]
	if objectNamed(objects, "CronJob", "descheduler") == nil {
		t.Fatal("missing CronJob descheduler")
	}
	cron := objectNamed(objects, "CronJob", "descheduler")
	if schedule, _, _ := unstructured.NestedString(cron.Object, "spec", "schedule"); schedule != "*/15 * * * *" {
		t.Errorf("schedule %q", schedule)
	}
	if selector, found, _ := unstructured.NestedMap(cron.Object, "spec", "jobTemplate", "spec", "template", "spec", "nodeSelector"); found && len(selector) > 0 {
		t.Errorf("nodeSelector %v", selector)
	}
	policy := objectNamed(objects, "ConfigMap", "descheduler")
	if policy == nil {
		t.Fatal("missing ConfigMap descheduler")
	}
	raw, _, _ := unstructured.NestedString(policy.Object, "data", "policy.yaml")
	for _, want := range []string{"maxNoOfPodsToEvictPerNode: 1", "kubevirt.io: virt-launcher", "LowNodeUtilization", "memory: 60", "memory: 75"} {
		if !strings.Contains(raw, want) {
			t.Errorf("policy lacks %q:\n%s", want, raw)
		}
	}
	for _, obj := range objects {
		for key := range obj.GetAnnotations() {
			if strings.HasPrefix(key, "helm.sh/hook") {
				t.Errorf("%s %s has %s", obj.GetKind(), obj.GetName(), key)
			}
		}
	}
}

func TestDeschedulerImageIsInTheImageList(t *testing.T) {
	bundle, _ := buildReal(t, "descheduler")
	if !slices.Contains(bundle.Images, "registry.k8s.io/descheduler/descheduler:v0.35.1") {
		t.Errorf("images %v", bundle.Images)
	}
}

func TestCoreReleaseExcludesLegacyDatabaseAndHarbor(t *testing.T) {
	cfg, err := LoadBuildConfig(filepath.Join("..", "..", "release", "components.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	bundle, _ := buildRealConfig(t, cfg)
	if len(bundle.Spec.UpgradeFrom) != 0 {
		t.Fatalf("first lean release advertises in-place upgrades from %v", bundle.Spec.UpgradeFrom)
	}
	for _, name := range []string{"cnpg", "percona-ps", "registry", "registry-native"} {
		if _, ok := bundle.Addons[name]; ok {
			t.Errorf("legacy or optional addon %s is in the core release", name)
		}
	}
	for _, group := range bundle.Groups {
		for _, obj := range group.Objects {
			if obj.GetKind() == "DatabaseVersion" ||
				strings.HasSuffix(obj.GetName(), ".cnpg.io") ||
				strings.HasSuffix(obj.GetName(), ".percona.com") {
				t.Errorf("legacy object %s %s is in group %s", obj.GetKind(), obj.GetName(), group.Name)
			}
		}
	}
	for _, image := range bundle.Images {
		for _, legacy := range []string{
			"cloudnative-pg/", "goharbor/", "percona/", "valkey/", "library/registry:",
			"redis_exporter:", "rclone/rclone:", "library/haproxy:",
		} {
			if strings.Contains(image, legacy) {
				t.Errorf("legacy image %s is in the core release", image)
			}
		}
	}
}

func TestBuildProductIsASeparateComponentWithItsOwnImages(t *testing.T) {
	buildImages := []string{"alpine/git:v2.54.0", "moby/buildkit:v0.31.2"}
	with, _ := buildReal(t, "build", "bedrock")
	if !Includes(with, "build") {
		t.Fatal("the release does not list the build component")
	}
	for _, image := range buildImages {
		if !slices.Contains(with.Images, image) {
			t.Errorf("the release with the build component lacks the image %s: %v", image, with.Images)
		}
	}
	if objects := with.Addons["build"]; len(objects) != 0 {
		t.Errorf("the build component installs no object, got %d", len(objects))
	}

	without, _ := buildReal(t, "bedrock")
	if Includes(without, "build") {
		t.Fatal("a release without the build component must not list it")
	}
	for _, image := range without.Images {
		if strings.Contains(image, "alpine/git") || strings.Contains(image, "buildkit") {
			t.Errorf("the release without the build component carries the build image %s", image)
		}
	}
	if len(without.Groups) == 0 || len(with.Groups) != len(without.Groups) {
		t.Errorf("the build component must not change the ordered groups: %d and %d", len(with.Groups), len(without.Groups))
	}
}
