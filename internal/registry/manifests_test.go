package registry

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	sigyaml "sigs.k8s.io/yaml"

	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

const pinnedDistribution = "docker.io/library/registry:3.1.5@sha256:4462e9291b968e7103f505f94c7613450e6939a5e74809470b3984353f116e8e"

func builtAddon(t *testing.T) release.Bundle {
	t.Helper()
	root := filepath.Join("..", "..")
	core, err := release.LoadBuildConfig(filepath.Join(root, "release", "components.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(core.Components, func(c release.ComponentConfig) bool { return c.Name == addons.Registry })
	if index < 0 {
		t.Fatal("the core release lacks the registry")
	}
	cfg := release.BuildConfig{K0sVersion: core.K0sVersion, Components: core.Components[index : index+1]}
	out := t.TempDir()
	opts := release.BuildOptions{Version: "v9.9.9", Image: "ghcr.io/cloudyfolks-io/bedrock:v9.9.9", Out: out, Helm: "helm", Root: root, CacheDir: t.TempDir()}
	if err := release.Build(cfg, opts); err != nil {
		t.Fatal(err)
	}
	bundle, err := release.Load(os.DirFS(out))
	if err != nil {
		t.Fatal(err)
	}
	return bundle
}

const gateImage = "ghcr.io/cloudyfolks-io/bedrock:v9.9.9"

// rendered is what an enabled add-on runs: the objects of its manifests and
// the workloads of the controller.
func rendered(t *testing.T, bundle release.Bundle, overrides map[string]string) []*unstructured.Unstructured {
	t.Helper()
	values := map[string]string{}
	for _, def := range settings.Catalog() {
		values[def.Key] = def.Default
	}
	for key, value := range overrides {
		def, known := settings.Lookup(key)
		if !known || def.Validate(value) != nil {
			t.Fatalf("setting %s=%q is not valid", key, value)
		}
		values[key] = value
	}
	def, _ := addons.Lookup(addons.Registry)
	vars, err := def.Vars(nil, values)
	if err != nil {
		t.Fatal(err)
	}
	objects, err := addons.Render(addons.Registry, bundle.AddonObjects(addons.Registry), vars)
	if err != nil {
		t.Fatal(err)
	}
	for _, obj := range objects {
		if obj.GetKind() == "Deployment" {
			t.Errorf("the add-on manifests run %s", obj.GetName())
		}
	}
	workloads, err := renderWorkloads(workloadInput{
		Settings: values, Image: componentImage(bundle), GateImage: gateImage, JWKSHash: "hash",
		JoinCIDR: "100.64.0.0/16", HostSources: []string{"10.0.0.11/32"},
	})
	if err != nil {
		t.Fatal(err)
	}
	objects = append(objects, workloads...)
	for _, obj := range objects {
		raw, _ := obj.MarshalJSON()
		if release.Placeholder.Match(raw) {
			t.Errorf("%s %s keeps a placeholder", obj.GetKind(), obj.GetName())
		}
		if obj.GetNamespace() != Namespace && obj.GetKind() != "ClusterRole" && obj.GetKind() != "ClusterRoleBinding" {
			t.Errorf("%s %s is in the namespace %q", obj.GetKind(), obj.GetName(), obj.GetNamespace())
		}
	}
	return objects
}

func named(t *testing.T, objects []*unstructured.Unstructured, kind, name string) *unstructured.Unstructured {
	t.Helper()
	for _, obj := range objects {
		if obj.GetKind() == kind && obj.GetName() == name {
			return obj
		}
	}
	t.Fatalf("no %s %s", kind, name)
	return nil
}

func has(objects []*unstructured.Unstructured, kind, name string) bool {
	return slices.ContainsFunc(objects, func(obj *unstructured.Unstructured) bool { return obj.GetKind() == kind && obj.GetName() == name })
}

type distributionConfig struct {
	Storage struct {
		S3 struct {
			Region, RegionEndpoint, Bucket, RootDirectory string
			ForcePathStyle, Secure                        bool
			AccessKey, SecretKey                          string
		}
		Redirect struct{ Disable bool }
		Delete   struct{ Enabled bool }
	}
	Auth struct {
		Token struct {
			Realm, Service, Issuer, JWKS string
			SigningAlgorithms            []string
			RootCertBundle               string
		}
		Htpasswd map[string]any
		Silly    map[string]any
	}
	HTTP struct {
		Addr         string
		RelativeURLs bool
	}
	Proxy *struct{ RemoteURL, TTL, CacheWriteTimeout, Username, Password string }
}

func configOf(t *testing.T, objects []*unstructured.Unstructured, name string) (distributionConfig, string) {
	t.Helper()
	raw, _, _ := unstructured.NestedString(named(t, objects, "ConfigMap", name).Object, "data", "config.yml")
	var config distributionConfig
	if err := sigyaml.UnmarshalStrict([]byte(raw), new(map[string]any)); err != nil {
		t.Fatal(err)
	}
	if err := sigyaml.Unmarshal([]byte(raw), &config); err != nil {
		t.Fatal(err)
	}
	return config, raw
}

// The write timeout bounds how long a stalled download blocks a blob.
func TestRegistryDocsStateTheRulesOfTheMirrors(t *testing.T) {
	mirror := &registryv1.RegistryMirror{ObjectMeta: metav1.ObjectMeta{Name: "dockerhub", UID: "uid-1"}, Spec: registryv1.RegistryMirrorSpec{Upstream: "docker.io"}}
	rendered, err := mirrorConfig(mirror, "bedrock-registry-mirrors")
	if err != nil {
		t.Fatal(err)
	}
	var config distributionConfig
	if err := sigyaml.Unmarshal([]byte(rendered), &config); err != nil {
		t.Fatal(err)
	}
	// A descriptor cache of one repository outlives the blob that the eviction
	// of another one removed, and the mirror then answers with an empty body.
	if strings.Contains(rendered, "blobdescriptor") {
		t.Errorf("the mirror caches blob descriptors:\n%s", rendered)
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "registry.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"`cachewritetimeout: " + config.Proxy.CacheWriteTimeout + "`",
		"kubectl -n " + Namespace + " rollout restart deployment " + mirrorWorkload("dockerhub"),
		// Distribution checks the address of every redirect that leaves the origin.
		"another host, port or scheme",
		"`" + string(MirrorSecretType) + "`",
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("docs/registry.md does not say %q", want)
		}
	}
}

func TestReleaseRendersTheRegistryOnS3BehindTheTokenService(t *testing.T) {
	bundle := builtAddon(t)
	if len(bundle.Groups) != 0 || len(bundle.Addons) != 1 {
		t.Fatalf("the registry component adds groups %v or other addons", bundle.Groups)
	}
	var distribution []string
	for _, image := range bundle.Images {
		if strings.Contains(image, "library/registry") {
			distribution = append(distribution, image)
		}
	}
	if len(distribution) != 1 || distribution[0] != pinnedDistribution {
		t.Fatalf("Distribution images %v, want only %s", distribution, pinnedDistribution)
	}
	if slices.ContainsFunc(bundle.Images, func(image string) bool { return strings.Contains(image, "harbor") }) {
		t.Fatalf("images %v", bundle.Images)
	}

	objects := rendered(t, bundle, map[string]string{
		"registry.host": "registry.example.com", "registry.replicas": "3",
	})
	hosted, hostedRaw := configOf(t, objects, "registry")
	s3 := hosted.Storage.S3
	if s3.RegionEndpoint != objectstorage.Endpoint || s3.Region != objectstorage.Region || !s3.ForcePathStyle || s3.Bucket != "bedrock-registry" {
		t.Errorf("storage %+v", s3)
	}
	// The RGW endpoint is plain HTTP inside the cluster: no CA applies.
	if s3.Secure || !strings.HasPrefix(s3.RegionEndpoint, "http://") {
		t.Errorf("secure %t with endpoint %s", s3.Secure, s3.RegionEndpoint)
	}
	if s3.AccessKey != "" || s3.SecretKey != "" {
		t.Error("the ConfigMap holds store credentials")
	}
	// Clients never reach RGW.
	if !hosted.Storage.Redirect.Disable || !hosted.Storage.Delete.Enabled {
		t.Errorf("redirect %+v delete %+v", hosted.Storage.Redirect, hosted.Storage.Delete)
	}
	token := hosted.Auth.Token
	if token.Realm != "https://registry.example.com/token" || token.Service != Service || token.Issuer != TokenIssuer || token.JWKS != "/etc/registry/trust/"+JWKSFile ||
		!slices.Equal(token.SigningAlgorithms, []string{"EdDSA"}) || token.RootCertBundle != "" || hosted.Auth.Htpasswd != nil || hosted.Auth.Silly != nil {
		t.Errorf("auth %+v", hosted.Auth)
	}
	if !hosted.HTTP.RelativeURLs || hosted.HTTP.Addr != ":5000" {
		t.Errorf("http %+v", hosted.HTTP)
	}
	for _, secret := range []string{"accesskey", "secretkey", "password", "secret:"} {
		if strings.Contains(strings.ToLower(hostedRaw), secret) {
			t.Errorf("a registry ConfigMap names %q", secret)
		}
	}
	// Seeded and tenant images live where no cache eviction can reach them.
	if hosted.Proxy != nil || hosted.Storage.S3.RootDirectory != "/hosted" {
		t.Fatalf("the hosted registry is a proxy or shares a root: %+v", hosted)
	}

	for _, name := range []string{"registry"} {
		deployment := named(t, objects, "Deployment", name)
		if replicas, _, _ := unstructured.NestedInt64(deployment.Object, "spec", "replicas"); replicas != 3 {
			t.Errorf("%s: replicas %d", name, replicas)
		}
		pod, _, _ := unstructured.NestedMap(deployment.Object, "spec", "template", "spec")
		if pod["automountServiceAccountToken"] != false {
			t.Errorf("%s mounts an API token", name)
		}
		container := pod["containers"].([]any)[0].(map[string]any)
		if container["image"] != pinnedDistribution {
			t.Errorf("%s: image %v", name, container["image"])
		}
		fromSecret := map[string]string{}
		for _, item := range container["env"].([]any) {
			env := item.(map[string]any)
			if ref, _, _ := unstructured.NestedString(env, "valueFrom", "secretKeyRef", "name"); ref != "" {
				fromSecret[env["name"].(string)] = ref
			} else if strings.Contains(env["name"].(string), "KEY") || strings.Contains(env["name"].(string), "SECRET") || strings.Contains(env["name"].(string), "PASSWORD") {
				t.Errorf("%s: %s is not read from a Secret", name, env["name"])
			}
		}
		if fromSecret[StoreAccessKey] != StoreIdentity || fromSecret[StoreSecretKey] != StoreIdentity || fromSecret[HTTPSecretKey] != HTTPSecret {
			t.Errorf("%s: secret env %v", name, fromSecret)
		}
		for _, item := range pod["volumes"].([]any) {
			volume := item.(map[string]any)
			if _, secret := volume["secret"]; secret {
				t.Errorf("%s mounts the Secret volume %v: a registry must not see the signing keys", name, volume["name"])
			}
		}
	}
	trust := named(t, objects, "Deployment", "registry").Object["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["volumes"].([]any)[1].(map[string]any)
	if name, _, _ := unstructured.NestedString(trust, "configMap", "name"); name != JWKSConfigMap {
		t.Fatalf("trust volume %v", trust)
	}

	tokenPod, _, _ := unstructured.NestedMap(named(t, objects, "Deployment", "registry-gate").Object, "spec", "template", "spec")
	args := tokenPod["containers"].([]any)[0].(map[string]any)["args"].([]any)
	for _, want := range []string{"registry", "gate", "--upstream=http://registry:5000", "--realm=https://registry.example.com/token", "--jwks=/trust/" + JWKSFile, "--key-file=/keys/" + KeyCurrent, "--service=" + Service} {
		if !slices.Contains(args, any(want)) {
			t.Errorf("gate args %v miss %s", args, want)
		}
	}
	keys := tokenPod["volumes"].([]any)[0].(map[string]any)["secret"].(map[string]any)
	if keys["secretName"] != KeysSecret || len(keys["items"].([]any)) != 1 || keys["items"].([]any)[0].(map[string]any)["key"] != KeyCurrent {
		t.Fatalf("the gate must mount the current key only: %v", keys)
	}
	gatePod := named(t, objects, "Deployment", "registry-gate").Object["spec"].(map[string]any)["template"].(map[string]any)
	spec := gatePod["spec"].(map[string]any)
	if image := spec["containers"].([]any)[0].(map[string]any)["image"]; image != gateImage {
		t.Fatalf("gate image %v", image)
	}
	// Uploads that run get ten minutes when a gate stops.
	if grace, _, _ := unstructured.NestedInt64(spec, "terminationGracePeriodSeconds"); grace <= 600 {
		t.Fatalf("gate grace period %d", grace)
	}
	for _, name := range []string{"registry"} {
		if hash, _, _ := unstructured.NestedString(named(t, objects, "Deployment", name).Object, "spec", "template", "metadata", "annotations", AnnotationJWKS); hash != "hash" {
			t.Errorf("%s: trust annotation %q", name, hash)
		}
	}
	policy := named(t, objects, "NetworkPolicy", "registry")
	raw, err := policy.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var admitted networkingv1.NetworkPolicy
	if err := json.Unmarshal(raw, &admitted); err != nil {
		t.Fatal(err)
	}
	var sources []string
	for _, rule := range admitted.Spec.Ingress {
		for _, peer := range rule.From {
			switch {
			case peer.IPBlock != nil:
				sources = append(sources, peer.IPBlock.CIDR)
			case peer.NamespaceSelector != nil:
				sources = append(sources, peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"]+"/"+peer.PodSelector.MatchLabels["app.kubernetes.io/name"])
			default:
				sources = append(sources, peer.PodSelector.MatchLabels["app"])
			}
		}
	}
	if !maps.Equal(admitted.Spec.PodSelector.MatchLabels, map[string]string{"app": "registry"}) ||
		!slices.Equal(sources, []string{"registry-gate", "traefik/traefik", "100.64.0.0/16", "10.0.0.11/32"}) {
		t.Fatalf("policy selects %v and admits %v", admitted.Spec.PodSelector, sources)
	}
	rules := named(t, objects, "ClusterRole", "bedrock-registry-gate").Object["rules"].([]any)
	for _, item := range rules {
		rule := item.(map[string]any)
		for _, resource := range rule["resources"].([]any) {
			if resource == "secrets" || resource == "*" {
				t.Errorf("the token service reads %v in every namespace", resource)
			}
		}
		verbs := []any{"get", "list", "watch", "create"}
		if slices.Equal(rule["resources"].([]any), []any{"events"}) {
			verbs = []any{"create", "patch"}
		}
		for _, verb := range rule["verbs"].([]any) {
			if !slices.Contains(verbs, verb) {
				t.Errorf("the token service may %v %v", verb, rule["resources"])
			}
		}
	}

	route := named(t, objects, "IngressRoute", "registry")
	routes, _, _ := unstructured.NestedSlice(route.Object, "spec", "routes")
	// Only a read goes around the gate.
	var got []string
	for _, item := range routes {
		entry := item.(map[string]any)
		service := entry["services"].([]any)[0].(map[string]any)["name"]
		got = append(got, fmt.Sprintf("%v %v %v", entry["priority"], entry["match"], service))
	}
	want := []string{
		"20 Host(`registry.example.com`) && PathPrefix(`/v2/`) registry-gate",
		"25 Host(`registry.example.com`) && PathPrefix(`/v2/`) && (Method(`GET`) || Method(`HEAD`)) registry",
		"27 Host(`registry.example.com`) && PathPrefix(`/v2/mirrors/`) registry-gate",
		"30 Host(`registry.example.com`) && Path(`/token`) registry-gate",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("routes %v", got)
	}
	issuer, _, _ := unstructured.NestedString(named(t, objects, "Certificate", "registry-public").Object, "spec", "issuerRef", "name")
	if issuer != "bedrock-ca" {
		t.Fatalf("issuer %q", issuer)
	}
}

// A mirror exists only for a RegistryMirror: a cluster without upstream
// access runs nothing that needs one.
func TestAddonRunsNoCacheByItself(t *testing.T) {
	bundle := builtAddon(t)
	objects := rendered(t, bundle, map[string]string{"registry.host": "registry.example.com"})
	for _, obj := range objects {
		if strings.Contains(obj.GetName(), "cache") || strings.Contains(obj.GetName(), "mirror") {
			t.Errorf("the add-on runs %s %s", obj.GetKind(), obj.GetName())
		}
	}
	if !has(objects, "Deployment", "registry") || !has(objects, "Deployment", "registry-gate") {
		t.Fatal("the hosted registry is missing")
	}

	def, _ := addons.Lookup(addons.Registry)
	if _, err := def.Vars(nil, map[string]string{}); err == nil {
		t.Fatal("a registry without a host rendered")
	}
	for reason, facts := range map[string]addons.Facts{
		"HostNotSet":          {CertManagerReady: true},
		"CertManagerNotReady": {Settings: map[string]string{"registry.host": "a.example.com"}},
		"Passed":              {CertManagerReady: true, Settings: map[string]string{"registry.host": "a.example.com"}},
	} {
		if verdict := def.Check(facts); verdict.Reason != reason || (verdict.State == addons.VerdictPassed) != (reason == "Passed") {
			t.Errorf("%s: verdict %+v", reason, verdict)
		}
	}
}

// A Secret volume that is not world-readable is owned by root and by the
// fsGroup of the pod. A non-root container can read it only when the pod sets
// fsGroup to a group of that container.
func TestNonRootPodsCanReadTheirSecretVolumes(t *testing.T) {
	bundle := builtAddon(t)
	objects := rendered(t, bundle, map[string]string{"registry.host": "registry.example.com"})
	checked := 0
	for _, obj := range objects {
		if obj.GetKind() != "Deployment" {
			continue
		}
		pod, _, _ := unstructured.NestedMap(obj.Object, "spec", "template", "spec")
		runAsUser, _, _ := unstructured.NestedInt64(pod, "securityContext", "runAsUser")
		runAsGroup, _, _ := unstructured.NestedInt64(pod, "securityContext", "runAsGroup")
		fsGroup, hasFSGroup, _ := unstructured.NestedInt64(pod, "securityContext", "fsGroup")
		volumes, _, _ := unstructured.NestedSlice(pod, "volumes")
		for _, raw := range volumes {
			volume, _ := raw.(map[string]any)
			secret, ok := volume["secret"].(map[string]any)
			if !ok {
				continue
			}
			modes := []int64{0o644}
			if mode, found, _ := unstructured.NestedInt64(secret, "defaultMode"); found {
				modes[0] = mode
			}
			items, _, _ := unstructured.NestedSlice(secret, "items")
			for _, rawItem := range items {
				if mode, found, _ := unstructured.NestedInt64(rawItem.(map[string]any), "mode"); found {
					modes = append(modes, mode)
				}
			}
			for _, mode := range modes {
				if mode&0o004 != 0 || runAsUser == 0 {
					continue
				}
				checked++
				if mode&0o040 == 0 || !hasFSGroup || fsGroup != runAsGroup {
					t.Errorf("Deployment %s: user %d group %d cannot read Secret volume %v with mode %#o (fsGroup %d set %t)",
						obj.GetName(), runAsUser, runAsGroup, volume["name"], mode, fsGroup, hasFSGroup)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no restricted Secret volume was checked")
	}
}
