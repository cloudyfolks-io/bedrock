package operator

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/hostruntime"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

func applyManifest(t *testing.T, ctx context.Context, c client.Client, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	for {
		var obj unstructured.Unstructured
		err := decoder.Decode(&obj)
		if err == io.EOF {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(obj.Object) == 0 {
			continue
		}
		if err := c.Create(ctx, &obj); err != nil {
			t.Fatalf("apply %s %s: %v", obj.GetKind(), obj.GetName(), err)
		}
	}
}

func impersonateAs(t *testing.T, cfg *rest.Config, username string, groups []string) client.Client {
	t.Helper()
	impersonated := rest.CopyConfig(cfg)
	impersonated.Impersonate = rest.ImpersonationConfig{UserName: username, Groups: groups}
	c, err := client.New(impersonated, client.Options{Scheme: newTestScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func waitForSecretPolicyEnforced(t *testing.T, ctx context.Context, c client.Client) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for i := 0; time.Now().Before(deadline); i++ {
		probe := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("policy-probe-%d", i), Namespace: "bedrock-system"}}
		err := c.Create(ctx, probe)
		if err == nil {
			_ = c.Delete(ctx, probe)
			time.Sleep(200 * time.Millisecond)
			continue
		}
		if apierrors.IsForbidden(err) {
			return
		}
		t.Fatalf("unexpected error waiting for the secret policy to be enforced: %v", err)
	}
	t.Fatal("the secret policy was never enforced by the API server")
}

func labeledAuthnSecret(name string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "bedrock-system",
			Labels:    map[string]string{commonv1.LabelAuthn: "true", commonv1.LabelKind: "Credential", commonv1.LabelName: name},
		},
		Data: map[string][]byte{"hash": []byte("x")},
	}
}

func TestAuthnSecretPolicy(t *testing.T) {
	admin, cfg := StartTestEnv(t)
	ctx := context.Background()
	for _, name := range []string{"bedrock-system", "other"} {
		if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
			t.Fatal(err)
		}
	}
	applyManifest(t, ctx, admin, filepath.Join("..", "..", "manifests", "85-authn", "10-rbac.yaml"))
	applyManifest(t, ctx, admin, filepath.Join("..", "..", "manifests", "85-authn", "20-secret-policy.yaml"))

	authn := impersonateAs(t, cfg, "system:serviceaccount:bedrock-system:bedrock-authn", []string{"system:serviceaccounts", "system:serviceaccounts:bedrock-system", "system:authenticated"})
	waitForSecretPolicyEnforced(t, ctx, authn)

	good := labeledAuthnSecret("good")
	if err := authn.Create(ctx, good); err != nil {
		t.Fatalf("a labeled Secret in bedrock-system must be created: %v", err)
	}
	good.Data["hash"] = []byte("y")
	if err := authn.Update(ctx, good); err != nil {
		t.Fatalf("a labeled Secret must stay updatable: %v", err)
	}

	unlabeled := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "unlabeled", Namespace: "bedrock-system"}}
	if err := authn.Create(ctx, unlabeled); !apierrors.IsForbidden(err) {
		t.Fatalf("an unlabeled Secret must be refused, got %v", err)
	}

	elsewhere := labeledAuthnSecret("elsewhere")
	elsewhere.Namespace = "other"
	if err := authn.Create(ctx, elsewhere); err == nil {
		t.Fatal("a Secret outside bedrock-system must be refused")
	}

	unlabel := good.DeepCopy()
	delete(unlabel.Labels, commonv1.LabelAuthn)
	if err := authn.Update(ctx, unlabel); !apierrors.IsForbidden(err) {
		t.Fatalf("removing the label must be refused, got %v", err)
	}

	if err := authn.Delete(ctx, good); err != nil {
		t.Fatalf("a labeled Secret must stay deletable: %v", err)
	}
}

func TestAgentReadsAuthnFiles(t *testing.T) {
	admin, cfg := StartTestEnv(t)
	ctx := context.Background()
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "bedrock-system"}}); err != nil {
		t.Fatal(err)
	}
	applyManifest(t, ctx, admin, filepath.Join("..", "..", "manifests", "90-bedrock", "agent-rbac.yaml"))
	for _, obj := range []client.Object{
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "bedrock-authn-apiserver", Namespace: "bedrock-system"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "bedrock-authn-webhook", Namespace: "bedrock-system"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "other-config", Namespace: "bedrock-system"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: hostruntime.RegistriesSecret, Namespace: "bedrock-system"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "other-secret", Namespace: "bedrock-system"}},
	} {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	node := impersonateAs(t, cfg, "system:node:x", []string{"system:nodes", "system:authenticated"})

	var cm corev1.ConfigMap
	if err := node.Get(ctx, client.ObjectKey{Namespace: "bedrock-system", Name: "bedrock-authn-apiserver"}, &cm); err != nil {
		t.Fatalf("a node must read the apiserver ConfigMap: %v", err)
	}
	var secret corev1.Secret
	if err := node.Get(ctx, client.ObjectKey{Namespace: "bedrock-system", Name: "bedrock-authn-webhook"}, &secret); err != nil {
		t.Fatalf("a node must read the webhook Secret: %v", err)
	}
	if err := node.Get(ctx, client.ObjectKey{Namespace: "bedrock-system", Name: hostruntime.RegistriesSecret}, &secret); err != nil {
		t.Fatalf("a node must read the registries Secret: %v", err)
	}
	for _, refused := range []error{
		node.Get(ctx, client.ObjectKey{Namespace: "bedrock-system", Name: "other-secret"}, &secret),
		node.List(ctx, &corev1.SecretList{}, client.InNamespace("bedrock-system")),
		node.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "bedrock-system", Name: hostruntime.RegistriesSecret}}),
	} {
		if !apierrors.IsForbidden(refused) {
			t.Fatalf("a node must only get the registries Secret, got %v", refused)
		}
	}
	var other corev1.ConfigMap
	if err := node.Get(ctx, client.ObjectKey{Namespace: "bedrock-system", Name: "other-config"}, &other); !apierrors.IsForbidden(err) {
		t.Fatalf("a node must not read any other object in bedrock-system, got %v", err)
	}
}

func TestAgentUpdatesOnlyItsOwnHostStatus(t *testing.T) {
	admin, cfg := StartTestEnv(t)
	ctx := context.Background()
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "bedrock-system"}}); err != nil {
		t.Fatal(err)
	}
	applyManifest(t, ctx, admin, filepath.Join("..", "..", "manifests", "90-bedrock", "agent-rbac.yaml"))
	for _, name := range []string{"x", "y"} {
		if err := admin.Create(ctx, &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleWorkload}}}); err != nil {
			t.Fatal(err)
		}
	}
	node := impersonateAs(t, cfg, "system:node:x", []string{"system:nodes", "system:authenticated"})

	update := func(name string, opts ...client.SubResourceUpdateOption) error {
		var host platformv1.Host
		if err := node.Get(ctx, client.ObjectKey{Name: name}, &host); err != nil {
			t.Fatal(err)
		}
		host.Status.ObservedGeneration++
		return node.Status().Update(ctx, &host, opts...)
	}
	// the API server enforces a new policy only after a moment
	deadline := time.Now().Add(20 * time.Second)
	err := update("y", client.DryRunAll)
	for err == nil && time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
		err = update("y", client.DryRunAll)
	}
	if !apierrors.IsInvalid(err) {
		t.Fatalf("a node must not update the status of another Host, got %v", err)
	}
	if err := update("x"); err != nil {
		t.Fatalf("a node must update the status of its own Host: %v", err)
	}
}

func TestAuthnReadsWhatAServiceAccountTokenNeeds(t *testing.T) {
	admin, cfg := StartTestEnv(t)
	ctx := context.Background()
	account := &iamv1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "ci", Namespace: "acme-web"}, Spec: iamv1.ServiceAccountSpec{Role: "viewer"}}
	for _, obj := range []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "bedrock-system"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme-web"}},
		&iamv1.Project{ObjectMeta: metav1.ObjectMeta{Name: "web"}, Spec: iamv1.ProjectSpec{TenantRef: "acme"}},
		customRole("acme-operator", "acme"),
		account,
	} {
		createValid(t, admin, obj)
	}
	applyManifest(t, ctx, admin, filepath.Join("..", "..", "manifests", "85-authn", "10-rbac.yaml"))
	authn := impersonateAs(t, cfg, "system:serviceaccount:bedrock-system:bedrock-authn", []string{"system:authenticated"})

	deadline := time.Now().Add(20 * time.Second)
	var got iamv1.ServiceAccount
	for err := authn.Get(ctx, client.ObjectKeyFromObject(account), &got); err != nil; err = authn.Get(ctx, client.ObjectKeyFromObject(account), &got) {
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := authn.Get(ctx, client.ObjectKey{Name: "web"}, &iamv1.Project{}); err != nil {
		t.Fatal(err)
	}
	if err := authn.Get(ctx, client.ObjectKey{Name: "acme-operator"}, &iamv1.Role{}); err != nil {
		t.Fatal(err)
	}
	used := metav1.Now()
	status := &iamv1.ServiceAccount{
		TypeMeta:   metav1.TypeMeta{APIVersion: iamv1.GroupVersion.String(), Kind: "ServiceAccount"},
		ObjectMeta: metav1.ObjectMeta{Name: account.Name, Namespace: account.Namespace},
		Status:     iamv1.ServiceAccountStatus{LastUsed: &used},
	}
	if err := ssa.ApplyStatus(ctx, authn, status, iamv1.AuthnFieldManager); err != nil {
		t.Fatal(err)
	}
	got.Spec.Role = "owner"
	if err := authn.Update(ctx, &got); !apierrors.IsForbidden(err) {
		t.Fatalf("authn may write accounts: %v", err)
	}
}
