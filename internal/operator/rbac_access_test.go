package operator

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	sigyaml "sigs.k8s.io/yaml"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

func operatorAs(t *testing.T, ctx context.Context, admin client.Client, cfg *rest.Config) client.Client {
	t.Helper()
	impersonated := rest.CopyConfig(cfg)
	impersonated.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:bedrock-system:bedrock-operator", Groups: []string{"system:serviceaccounts", "system:serviceaccounts:bedrock-system", "system:authenticated"}}
	c, err := client.New(impersonated, client.Options{Scheme: newTestScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	var cluster platformv1.Cluster
	if err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); !apierrors.IsForbidden(err) {
		t.Fatalf("envtest must enforce RBAC before the binding exists: %v", err)
	}
	body, err := os.ReadFile(filepath.Join("..", "..", "manifests", "90-bedrock", "operator-rbac.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var role rbacv1.ClusterRole
	if err := sigyaml.Unmarshal(body, &role); err != nil {
		t.Fatal(err)
	}
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: operatorDeployment, Namespace: release.SystemNamespace}}
	binding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: operatorDeployment},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: operatorDeployment, Namespace: release.SystemNamespace}},
	}
	for _, obj := range []client.Object{&role, account, binding} {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

func TestOperatorRBACCoversApplyingARelease(t *testing.T) {
	admin, cfg := StartTestEnv(t)
	ctx := context.Background()
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}}); err != nil {
		t.Fatal(err)
	}
	createClusterWithStatus(t, ctx, admin, platformv1.ClusterStatus{Version: "v0.0.9"})
	operator := operatorAs(t, ctx, admin, cfg)
	r := &ClusterReconciler{Client: operator, APIReader: operator, Bundle: rbacBundle(t), Gates: release.Gates{}, Interval: 100 * time.Millisecond, GroupTimeout: 10 * time.Second}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: platformv1.ClusterName}}); err != nil {
		t.Fatalf("the operator role does not cover applying a release: %v", err)
	}
	if got := getCluster(t, ctx, admin).Status.Version; got != "v0.1.0-test" {
		t.Fatalf("recorded version %q", got)
	}
}
