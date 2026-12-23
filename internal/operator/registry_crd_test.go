package operator

import (
	"context"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
)

func registryObject(name string) *registryv1.Registry {
	return &registryv1.Registry{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}
}

func TestRegistryValidation(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()

	full := registryObject("full")
	full.Spec.QuotaGB = ptr.To(int64(10))
	full.Spec.ForceDestroy = true
	full.Spec.Retention = &registryv1.RegistryRetention{KeepLastN: ptr.To(int32(10)), RetainDays: ptr.To(int32(30)), TagPattern: "v*", RetainUntagged: true, Schedule: "daily"}
	full.Spec.Webhook = &registryv1.RegistryWebhook{URL: "https://hooks.example.test/x", AuthHeaderSecretRef: &registryv1.RegistrySecretKeyRef{Name: "hook", Key: "token"}}
	createValid(t, c, full)
	full.Status.Host = "registry.example.test"
	full.Status.Path = "acme/images"
	full.Status.UsedBytes = ptr.To(int64(10))
	full.Status.HardBytes = 100
	full.Status.RepositoryCount = ptr.To(int64(2))
	full.Status.TagCount, full.Status.UntaggedCount = ptr.To(int64(3)), ptr.To(int64(1))
	full.Status.Repositories = []registryv1.RegistryRepository{{Name: "app", TagCount: 3, Tags: []registryv1.RegistryTag{{Name: "v1", Digest: "sha256:00", PushedAt: metav1.Now(), SizeBytes: 1}}}}
	full.Status.LastScanTime = &metav1.Time{Time: time.Now()}
	if err := c.Status().Update(ctx, full); err != nil {
		t.Fatalf("status must be writable through the status subresource: %v", err)
	}
	zero := registryObject("zero")
	zero.Spec.QuotaGB = ptr.To(int64(0))
	createInvalid(t, c, zero, "spec.quotaGB")

	negative := registryObject("negative")
	negative.Spec.QuotaGB = ptr.To(int64(-1))
	createInvalid(t, c, negative, "spec.quotaGB")
}

func TestRegistryRetentionRanges(t *testing.T) {
	c, _ := StartTestEnv(t)
	cases := []struct {
		name      string
		retention registryv1.RegistryRetention
		field     string
	}{
		{"keep-zero", registryv1.RegistryRetention{KeepLastN: ptr.To(int32(0))}, "keepLastN"},
		{"keep-big", registryv1.RegistryRetention{KeepLastN: ptr.To(int32(1001))}, "keepLastN"},
		{"days-zero", registryv1.RegistryRetention{RetainDays: ptr.To(int32(0))}, "retainDays"},
		{"days-big", registryv1.RegistryRetention{RetainDays: ptr.To(int32(3651))}, "retainDays"},
		{"schedule", registryv1.RegistryRetention{Schedule: "weekly"}, "schedule"},
	}
	for _, tc := range cases {
		registry := registryObject(tc.name)
		registry.Spec.Retention = &tc.retention
		createInvalid(t, c, registry, tc.field)
	}
	for _, edge := range []registryv1.RegistryRetention{{KeepLastN: ptr.To(int32(1))}, {KeepLastN: ptr.To(int32(1000))}, {RetainDays: ptr.To(int32(1))}, {RetainDays: ptr.To(int32(3650))}, {Schedule: "off"}, {Schedule: "hourly"}} {
		registry := registryObject("edge-" + strings.ToLower(edge.Schedule) + string(rune('a'+ptr.Deref(edge.KeepLastN, 0)%26)) + string(rune('a'+ptr.Deref(edge.RetainDays, 0)%26)))
		registry.Spec.Retention = &edge
		createValid(t, c, registry)
	}
}

func TestRegistryWebhookNeedsAnHTTPSURL(t *testing.T) {
	c, _ := StartTestEnv(t)
	for name, url := range map[string]string{"ftp": "ftp://example.test/x", "empty": "", "space": "https://a b", "http": "http://hooks.example.test/x"} {
		registry := registryObject("hook-" + name)
		registry.Spec.Webhook = &registryv1.RegistryWebhook{URL: url}
		createInvalid(t, c, registry, "url")
	}
	registry := registryObject("hook-ok")
	registry.Spec.Webhook = &registryv1.RegistryWebhook{URL: "https://hooks.example.test/x"}
	createValid(t, c, registry)
}

func TestRegistryHasNoName(t *testing.T) {
	c, _ := StartTestEnv(t)
	named := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": registryv1.GroupVersion.String(), "kind": "Registry",
		"metadata": map[string]any{"name": "named", "namespace": "default"},
		"spec":     map[string]any{"name": "acme-named"},
	}}
	err := c.Create(context.Background(), named, client.FieldValidation(metav1.FieldValidationStrict))
	if err == nil || !strings.Contains(err.Error(), "spec.name") {
		t.Fatalf("err = %v", err)
	}
}

func credentialObject(name, registry, permission string) *registryv1.RegistryCredential {
	return &registryv1.RegistryCredential{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       registryv1.RegistryCredentialSpec{RegistryRef: registryv1.RegistryReference{Name: registry}, Permission: permission},
	}
}

func TestRegistryCredentialValidation(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()

	for _, permission := range []string{"pull", "pushPull", "manage"} {
		credential := credentialObject("ok-"+strings.ToLower(permission), "images", permission)
		createValid(t, c, credential)
	}
	credential := credentialObject("status", "images", "pull")
	createValid(t, c, credential)
	credential.Status.SecretName = "status-docker"
	credential.Status.Username = "robot+acme+status"
	credential.Status.SecretReset = "one"
	if err := c.Status().Update(ctx, credential); err != nil {
		t.Fatalf("status must be writable through the status subresource: %v", err)
	}
	createInvalid(t, c, credentialObject("bad-permission", "images", "admin"), "spec.permission")
	createInvalid(t, c, credentialObject("no-permission", "images", ""), "spec.permission")
	createInvalid(t, c, credentialObject("no-registry", "", "pull"), "spec.registryRef")
}

func TestRegistryCredentialSpecIsImmutable(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()

	credential := credentialObject("fixed", "images", "pull")
	createValid(t, c, credential)
	credential.Spec.Permission = "manage"
	updateInvalid(t, c, credential, "spec is immutable")
	var stored registryv1.RegistryCredential
	if err := c.Get(ctx, client.ObjectKeyFromObject(credential), &stored); err != nil {
		t.Fatal(err)
	}
	stored.Spec.RegistryRef.Name = "other"
	updateInvalid(t, c, &stored, "spec is immutable")
}

func TestRegistryManifestOfTheEndToEndSuiteIsValid(t *testing.T) {
	c, _ := StartTestEnv(t)
	script, err := os.ReadFile("../../hack/e2e/tenant/registry.sh")
	if err != nil {
		t.Fatal(err)
	}
	manifest := regexp.MustCompile(`(?s)<<REGISTRY\n(.*?)\nREGISTRY\n`).FindSubmatch(script)
	if manifest == nil {
		t.Fatal("registry.sh has no REGISTRY document")
	}
	// The script names the Registry per run.
	for _, document := range strings.Split(strings.ReplaceAll(string(manifest[1]), "$name", "images"), "\n---\n") {
		object := &unstructured.Unstructured{}
		if err := yaml.Unmarshal([]byte(document), &object.Object); err != nil {
			t.Fatal(err)
		}
		object.SetNamespace("default")
		if err := c.Create(context.Background(), object, client.FieldValidation(metav1.FieldValidationStrict)); err != nil {
			t.Errorf("%s %s: %v", object.GetKind(), object.GetName(), err)
		}
	}
}
