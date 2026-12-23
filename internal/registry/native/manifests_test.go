package native

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	sigyaml "sigs.k8s.io/yaml"

	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

const pinnedDistribution = "docker.io/library/registry:3.1.5@sha256:4462e9291b968e7103f505f94c7613450e6939a5e74809470b3984353f116e8e"

func builtAddon(t *testing.T) release.Bundle {
	t.Helper()
	root := filepath.Join("..", "..", "..")
	core, err := release.LoadBuildConfig(filepath.Join(root, "release", "components.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(core.Components, func(c release.ComponentConfig) bool { return c.Name == addons.RegistryNative }) {
		t.Fatal("the core release lists the optional native registry")
	}
	cfg, err := release.WithOptional(release.BuildConfig{K0sVersion: core.K0sVersion}, filepath.Join(root, "release", "optional", "registry-native.yaml"))
	if err != nil {
		t.Fatal(err)
	}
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
	def, _ := addons.Lookup(addons.RegistryNative)
	vars, err := def.Vars(nil, values)
	if err != nil {
		t.Fatal(err)
	}
	objects, err := addons.Render(addons.RegistryNative, bundle.AddonObjects(addons.RegistryNative), vars)
	if err != nil {
		t.Fatal(err)
	}
	if objects, err = def.Adjust(objects, values); err != nil {
		t.Fatal(err)
	}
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

// The write timeout bounds a slow download and also how long a stalled one blocks a blob.
func TestRegistryDocsStateTheRulesOfTheCache(t *testing.T) {
	objects := rendered(t, builtAddon(t), map[string]string{
		"registry-native.host": "registry.example.com", "registry-native.cache-upstream": "https://registry-1.docker.io",
	})
	cache, _ := configOf(t, objects, "registry-cache")
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "registry-native.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"`cachewritetimeout: " + cache.Proxy.CacheWriteTimeout + "`",
		"kubectl -n " + Namespace + " rollout restart deployment " + named(t, objects, "Deployment", "registry-cache").GetName(),
		// Distribution checks the address of every redirect that leaves the origin.
		"another host, port or scheme",
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("docs/registry-native.md does not say %q", want)
		}
	}
}

func TestOptionalReleaseRendersTheRegistryOnS3BehindTheTokenService(t *testing.T) {
	bundle := builtAddon(t)
	if len(bundle.Groups) != 0 || len(bundle.Addons) != 1 {
		t.Fatalf("the optional file adds groups %v or other addons", bundle.Groups)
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
		"registry-native.host": "registry.example.com", "registry-native.cache-host": "mirror.example.com",
		"registry-native.cache-upstream": "https://registry-1.docker.io", "registry-native.cache-ttl": "72h", "registry-native.replicas": "3",
	})
	hosted, hostedRaw := configOf(t, objects, "registry")
	cache, cacheRaw := configOf(t, objects, "registry-cache")
	for name, config := range map[string]distributionConfig{"registry": hosted, "registry-cache": cache} {
		s3 := config.Storage.S3
		if s3.RegionEndpoint != objectstorage.Endpoint || s3.Region != objectstorage.Region || !s3.ForcePathStyle || s3.Bucket != "bedrock-oci-registry" {
			t.Errorf("%s: storage %+v", name, s3)
		}
		// The RGW endpoint is plain HTTP inside the cluster: no CA applies.
		if s3.Secure || !strings.HasPrefix(s3.RegionEndpoint, "http://") {
			t.Errorf("%s: secure %t with endpoint %s", name, s3.Secure, s3.RegionEndpoint)
		}
		if s3.AccessKey != "" || s3.SecretKey != "" {
			t.Errorf("%s: the ConfigMap holds store credentials", name)
		}
		// Clients never reach RGW, and the cache must be able to evict.
		if !config.Storage.Redirect.Disable || !config.Storage.Delete.Enabled {
			t.Errorf("%s: redirect %+v delete %+v", name, config.Storage.Redirect, config.Storage.Delete)
		}
		token := config.Auth.Token
		if token.Realm != "https://registry.example.com/token" || token.Issuer != TokenIssuer || token.JWKS != "/etc/registry/trust/"+JWKSFile ||
			!slices.Equal(token.SigningAlgorithms, []string{"EdDSA"}) || token.RootCertBundle != "" || config.Auth.Htpasswd != nil || config.Auth.Silly != nil {
			t.Errorf("%s: auth %+v", name, config.Auth)
		}
		if !config.HTTP.RelativeURLs || config.HTTP.Addr != ":5000" {
			t.Errorf("%s: http %+v", name, config.HTTP)
		}
	}
	for _, raw := range []string{hostedRaw, cacheRaw} {
		for _, secret := range []string{"accesskey", "secretkey", "password", "secret:"} {
			if strings.Contains(strings.ToLower(raw), secret) {
				t.Errorf("a registry ConfigMap names %q", secret)
			}
		}
	}
	if hosted.Auth.Token.Service != Service || cache.Auth.Token.Service != CacheService || Service == CacheService {
		t.Fatalf("services %q and %q", hosted.Auth.Token.Service, cache.Auth.Token.Service)
	}
	// Seeded and tenant images live where no cache eviction can reach them.
	if hosted.Proxy != nil || hosted.Storage.S3.RootDirectory != "/hosted" {
		t.Fatalf("the hosted registry is a proxy or shares a root: %+v", hosted)
	}
	if cache.Proxy == nil || cache.Proxy.RemoteURL != "https://registry-1.docker.io" || cache.Proxy.TTL != "72h" ||
		cache.Proxy.Username != "" || cache.Proxy.Password != "" || cache.Storage.S3.RootDirectory != "/cache" {
		t.Fatalf("cache %+v root %s", cache.Proxy, cache.Storage.S3.RootDirectory)
	}
	// A cold pull waits until the whole blob is fetched and verified.
	if cache.Proxy.CacheWriteTimeout != "1h" {
		t.Fatalf("cache write timeout %q", cache.Proxy.CacheWriteTimeout)
	}
	if strings.HasPrefix(cache.Storage.S3.RootDirectory, hosted.Storage.S3.RootDirectory) || strings.HasPrefix(hosted.Storage.S3.RootDirectory, cache.Storage.S3.RootDirectory) {
		t.Fatal("the cache root and the hosted root overlap")
	}

	for _, name := range []string{"registry", "registry-cache"} {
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

	tokenPod, _, _ := unstructured.NestedMap(named(t, objects, "Deployment", "registry-token").Object, "spec", "template", "spec")
	args := tokenPod["containers"].([]any)[0].(map[string]any)["args"].([]any)
	for _, want := range []string{"registry", "token-server", "--key-file=/keys/" + KeyCurrent, "--service=" + Service, "--cache-service=" + CacheService} {
		if !slices.Contains(args, any(want)) {
			t.Errorf("token service args %v miss %s", args, want)
		}
	}
	keys := tokenPod["volumes"].([]any)[0].(map[string]any)["secret"].(map[string]any)
	if keys["secretName"] != KeysSecret || len(keys["items"].([]any)) != 1 || keys["items"].([]any)[0].(map[string]any)["key"] != KeyCurrent {
		t.Fatalf("the token service must mount the current key only: %v", keys)
	}
	rules := named(t, objects, "ClusterRole", "bedrock-registry-token").Object["rules"].([]any)
	for _, item := range rules {
		rule := item.(map[string]any)
		for _, resource := range rule["resources"].([]any) {
			if resource == "secrets" || resource == "*" {
				t.Errorf("the token service reads %v in every namespace", resource)
			}
		}
		for _, verb := range rule["verbs"].([]any) {
			if !slices.Contains([]any{"get", "list", "watch", "create"}, verb) {
				t.Errorf("the token service may %v %v", verb, rule["resources"])
			}
		}
	}

	route := named(t, objects, "IngressRoute", "registry")
	routes, _, _ := unstructured.NestedSlice(route.Object, "spec", "routes")
	if len(routes) != 2 || routes[0].(map[string]any)["match"] != "Host(`registry.example.com`) && PathPrefix(`/v2/`)" ||
		routes[1].(map[string]any)["match"] != "Host(`registry.example.com`) && Path(`/token`)" {
		t.Fatalf("routes %v", routes)
	}
	if !has(objects, "IngressRoute", "registry-cache") || !has(objects, "Certificate", "registry-cache-public") {
		t.Fatal("a cache with a host has no public route")
	}
	issuer, _, _ := unstructured.NestedString(named(t, objects, "Certificate", "registry-public").Object, "spec", "issuerRef", "name")
	if issuer != "bedrock-ca" {
		t.Fatalf("issuer %q", issuer)
	}
}

func TestAirGappedClusterRunsNoCache(t *testing.T) {
	bundle := builtAddon(t)
	airgapped := rendered(t, bundle, map[string]string{"registry-native.host": "registry.example.com", "registry-native.cache-host": "mirror.example.com"})
	for _, obj := range airgapped {
		if strings.Contains(obj.GetName(), "cache") {
			t.Errorf("a cluster without an upstream runs %s %s", obj.GetKind(), obj.GetName())
		}
	}
	if !has(airgapped, "Deployment", "registry") || !has(airgapped, "Deployment", "registry-token") {
		t.Fatal("the hosted registry is missing")
	}
	internal := rendered(t, bundle, map[string]string{"registry-native.host": "registry.example.com", "registry-native.cache-upstream": "https://registry-1.docker.io"})
	if !has(internal, "Deployment", "registry-cache") || has(internal, "IngressRoute", "registry-cache") || has(internal, "Certificate", "registry-cache-public") {
		t.Fatal("a cache without a host must stay inside the cluster")
	}

	def, _ := addons.Lookup(addons.RegistryNative)
	if _, err := def.Vars(nil, map[string]string{}); err == nil {
		t.Fatal("a registry without a host rendered")
	}
	if _, err := def.Vars(nil, map[string]string{"registry-native.host": "a.example.com", "registry-native.cache-host": "a.example.com"}); err == nil {
		t.Fatal("the cache took the host of the registry")
	}
	for reason, facts := range map[string]addons.Facts{
		"HostNotSet":          {CertManagerReady: true},
		"HarborEnabled":       {CertManagerReady: true, Settings: map[string]string{"registry-native.host": "a.example.com"}, EnabledAddons: map[string]bool{addons.Registry: true}},
		"CertManagerNotReady": {Settings: map[string]string{"registry-native.host": "a.example.com"}},
		"Passed":              {CertManagerReady: true, Settings: map[string]string{"registry-native.host": "a.example.com"}},
	} {
		if verdict := def.Check(facts); verdict.Reason != reason || (verdict.State == addons.VerdictPassed) != (reason == "Passed") {
			t.Errorf("%s: verdict %+v", reason, verdict)
		}
	}
	for value, valid := range map[string]bool{
		"https://registry-1.docker.io": true, "https://ghcr.io/": true, "": true,
		"http://registry-1.docker.io": false, "https://user:pass@ghcr.io": false, "https://ghcr.io/v2": false, "https://ghcr.io?x=1": false, "ghcr.io": false,
	} {
		def, _ := settings.Lookup("registry-native.cache-upstream")
		if (def.Validate(value) == nil) != valid {
			t.Errorf("upstream %q valid=%t", value, !valid)
		}
	}
}

func TestOptionalFilesCannotChangeTheCore(t *testing.T) {
	write := func(body string) string {
		path := filepath.Join(t.TempDir(), "optional.yaml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	core := release.BuildConfig{Components: []release.ComponentConfig{{Name: "loki", Addon: true}}}
	for name, body := range map[string]string{
		"core group":     "components:\n  - name: extra\n    order: 95\n    dirs: [manifests/x]\n",
		"crds to a core": "components:\n  - name: extra\n    addon: true\n    crdsToGroup: crds\n",
		"duplicate":      "components:\n  - name: loki\n    addon: true\n",
		"k0s override":   "k0sVersion: v0\ncomponents:\n  - name: extra\n    addon: true\n",
		"empty":          "components: []\n",
	} {
		if _, err := release.WithOptional(core, write(body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	merged, err := release.WithOptional(core, write("components:\n  - name: extra\n    addon: true\n"))
	if err != nil || len(merged.Components) != 2 || len(core.Components) != 1 {
		t.Fatalf("merged %+v: %v", merged, err)
	}
}

// A Secret volume that is not world-readable is owned by root and by the
// fsGroup of the pod. A non-root container can read it only when the pod sets
// fsGroup to a group of that container.
func TestNonRootPodsCanReadTheirSecretVolumes(t *testing.T) {
	bundle := builtAddon(t)
	objects := rendered(t, bundle, map[string]string{
		"registry-native.host": "registry.example.com", "registry-native.cache-upstream": "https://registry-1.docker.io",
	})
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
