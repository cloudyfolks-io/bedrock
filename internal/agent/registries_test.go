package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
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
