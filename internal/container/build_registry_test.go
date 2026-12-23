package container

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/hostruntime"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

func trustingInput(buildType string) BuildInput {
	in := withBuildSpec(func(spec *computev1.BuildSpec) { spec.Type = buildType })
	in.RegistryHost, in.RegistryCA = "registry.test", "pem"
	return in
}

func configMapData(t *testing.T, rendered Rendered) map[string]string {
	t.Helper()
	if rendered.ConfigMap == nil {
		t.Fatal("no ConfigMap")
	}
	data, _, _ := unstructured.NestedStringMap(rendered.ConfigMap.Object, "data")
	return data
}

func mountOf(container corev1.Container, path string) *corev1.VolumeMount {
	for _, mount := range container.VolumeMounts {
		if mount.MountPath == path {
			return &mount
		}
	}
	return nil
}

func buildEnv(container corev1.Container, name string) string {
	for _, env := range container.Env {
		if env.Name == name {
			return env.Value
		}
	}
	return ""
}

func TestDockerfileBuildTrustsTheHostedRegistry(t *testing.T) {
	job, rendered := mustRenderBuild(t, trustingInput(computev1.BuildTypeDockerfile))
	data := configMapData(t, rendered)
	want := "[registry.\"registry.test\"]\n  ca = [\"/etc/buildkit/registry-ca.crt\"]\n"
	if data["buildkitd.toml"] != want || data["registry-ca.crt"] != "pem" {
		t.Fatalf("data %q", data)
	}
	build := containerNamed(t, job.Spec.Template.Spec.Containers, buildContainerName)
	for path, key := range map[string]string{"/etc/buildkit/buildkitd.toml": "buildkitd.toml", "/etc/buildkit/registry-ca.crt": "registry-ca.crt"} {
		if mount := mountOf(build, path); mount == nil || mount.SubPath != key {
			t.Fatalf("mount of %s: %+v", path, mount)
		}
	}
	if buildEnv(build, "BUILDKITD_FLAGS") != "--config /etc/buildkit/buildkitd.toml" {
		t.Fatalf("env %v", build.Env)
	}
}

func TestBuildkitdConfigKeepsOneTableForTheHostedRegistry(t *testing.T) {
	got := BuildkitdConfig([]settings.RegistryMirror{{Upstream: "registry.test", Target: "r.test/a"}}, "registry.test")
	want := "[registry.\"registry.test\"]\n  mirrors = [\"r.test/a\"]\n  ca = [\"/etc/buildkit/registry-ca.crt\"]\n"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

// The lifecycle reads the system certificates and every directory of
// SSL_CERT_DIR.
func TestBuildpacksBuildTrustsTheHostedRegistry(t *testing.T) {
	job, rendered := mustRenderBuild(t, trustingInput(computev1.BuildTypeBuildpacks))
	if data := configMapData(t, rendered); data["registry-ca.crt"] != "pem" || len(data) != 1 {
		t.Fatalf("data %q", data)
	}
	pod := job.Spec.Template.Spec
	for _, container := range append(pod.InitContainers[1:], pod.Containers...) {
		registry := mountOf(container, dockerConfigDir) != nil
		trusts := mountOf(container, "/etc/bedrock-registry-ca") != nil && buildEnv(container, "SSL_CERT_DIR") == "/etc/ssl/certs:/etc/bedrock-registry-ca"
		if registry != trusts {
			t.Fatalf("%s reads the registry %t, trusts it %t", container.Name, registry, trusts)
		}
	}
}

func TestBuildResolverReadsTheHostedRegistry(t *testing.T) {
	c := fake.NewClientBuilder().WithObjects(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "bedrock-system", Name: hostruntime.RegistriesSecret},
		Data:       map[string][]byte{hostruntime.RegistriesKey: []byte(`[{"Registry":"registry.test","CA":"pem"}]`)},
	}).Build()
	in, gate, err := BuildResolver{Client: c}.stepRegistry(t.Context(), computev1.Build{}, BuildInput{})
	if err != nil || gate != nil || in.RegistryHost != "registry.test" || in.RegistryCA != "pem" {
		t.Fatalf("got %q %q %v %v", in.RegistryHost, in.RegistryCA, gate, err)
	}
}
