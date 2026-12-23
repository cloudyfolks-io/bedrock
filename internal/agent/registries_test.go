package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/hostruntime"
)

func TestTickTrustsTheRegistriesOfTheSecret(t *testing.T) {
	ctx := context.Background()
	createCluster(t, platformv1.ClusterSpec{})
	deps, _ := managedEnv(t, "node-registries")
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "bedrock-system"}}
	if err := client.IgnoreAlreadyExists(k8sClient.Create(ctx, namespace)); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(deps.Root, "etc", "k0s", "containerd.d", "certs.d", "registry.example.com")
	tickHost(t, deps)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("no Secret, no entry: %v", err)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "bedrock-system", Name: hostruntime.RegistriesSecret},
		Data:       map[string][]byte{hostruntime.RegistriesKey: []byte(`[{"Registry":"registry.example.com","CA":"pem"}]`)},
	}
	if err := k8sClient.Create(ctx, secret); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, secret) })
	tickHost(t, deps)
	if ca, err := os.ReadFile(filepath.Join(dir, "ca.crt")); err != nil || string(ca) != "pem" {
		t.Fatalf("ca.crt %q %v", ca, err)
	}

	watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	refused := interceptor.NewClient(watching, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, isSecret := obj.(*corev1.Secret); isSecret && key.Name == hostruntime.RegistriesSecret {
			return errors.New("forbidden")
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	deps.Version = "next"
	if err := Tick(ctx, refused, deps); err != nil {
		t.Fatal(err)
	}
	if cond := requireCondition(t, "node-registries", platformv1.ConditionManagementApplied); cond.Status != metav1.ConditionFalse || cond.Reason != "RegistriesUnreadable" {
		t.Fatalf("condition %+v", cond)
	}
	if _, err := os.Stat(filepath.Join(dir, "ca.crt")); err != nil {
		t.Fatalf("an unreadable Secret keeps the files: %v", err)
	}

	if err := k8sClient.Delete(ctx, secret); err != nil {
		t.Fatal(err)
	}
	tickHost(t, deps)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("the entry goes with the Secret: %v", err)
	}
}

func TestTickTrustsTheRegistriesWithoutManagement(t *testing.T) {
	ctx := context.Background()
	createCluster(t, platformv1.ClusterSpec{})
	createHost(t, "node-unmanaged-registries", false)
	deps := newDeps(&host.FakeExec{}, time.Now())
	deps.Node = "node-unmanaged-registries"
	deps.Root = t.TempDir()
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "bedrock-system"}}
	if err := client.IgnoreAlreadyExists(k8sClient.Create(ctx, namespace)); err != nil {
		t.Fatal(err)
	}
	certs := filepath.Join(deps.Root, "etc", "k0s", "containerd.d", "certs.d")
	if err := host.EnsureMirror(deps.Root, "https://mirror.example.com"); err != nil {
		t.Fatal(err)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "bedrock-system", Name: hostruntime.RegistriesSecret},
		Data:       map[string][]byte{hostruntime.RegistriesKey: []byte(`[{"Registry":"registry.example.com","CA":"pem"}]`)},
	}
	if err := k8sClient.Create(ctx, secret); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, secret) })
	h := tickHost(t, deps)
	if ca, err := os.ReadFile(filepath.Join(certs, "registry.example.com", "ca.crt")); err != nil || string(ca) != "pem" {
		t.Fatalf("ca.crt %q %v", ca, err)
	}
	if cond := requireCondition(t, h.Name, platformv1.ConditionManagementApplied); cond.Reason != "ManagementDisabled" || cond.Message != "" {
		t.Fatalf("condition %+v", cond)
	}
	if err := k8sClient.Delete(ctx, secret); err != nil {
		t.Fatal(err)
	}
	tickHost(t, deps)
	if _, err := os.Stat(filepath.Join(certs, "registry.example.com")); !os.IsNotExist(err) {
		t.Fatalf("the entry goes with the Secret: %v", err)
	}
	if _, err := os.Stat(filepath.Join(certs, "_default", "hosts.toml")); err != nil {
		t.Fatalf("the mirror of join stays: %v", err)
	}
}

func TestAHandWrittenEntryOfTheRegistryDoesNotFailTheHost(t *testing.T) {
	ctx := context.Background()
	createCluster(t, platformv1.ClusterSpec{})
	deps, _ := managedEnv(t, "node-own-entry")
	deps.Apply = hostruntime.Apply
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "bedrock-system"}}
	if err := client.IgnoreAlreadyExists(k8sClient.Create(ctx, namespace)); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(deps.Root, "etc", "k0s", "containerd.d", "certs.d", "registry.example.com")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hosts.toml"), []byte("server = \"https://own\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "bedrock-system", Name: hostruntime.RegistriesSecret},
		Data:       map[string][]byte{hostruntime.RegistriesKey: []byte(`[{"Registry":"registry.example.com","CA":"pem"}]`)},
	}
	if err := k8sClient.Create(ctx, secret); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, secret) })
	mirrors := func() platformv1.StepResult {
		h := tickHost(t, deps)
		if cond := requireCondition(t, h.Name, platformv1.ConditionManagementApplied); cond.Status != metav1.ConditionTrue {
			t.Fatalf("condition %+v", cond)
		}
		for _, step := range h.Status.Applied.Steps {
			if step.Name == "containerdMirrors" {
				return step
			}
		}
		t.Fatal("no containerdMirrors step")
		return platformv1.StepResult{}
	}
	if step := mirrors(); !strings.Contains(step.Message, "hand-written") {
		t.Fatalf("step %+v", step)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if step := mirrors(); step.Message != "" {
		t.Fatalf("step %+v", step)
	}
	if _, err := os.Stat(filepath.Join(dir, "ca.crt")); err != nil {
		t.Fatal(err)
	}
}
