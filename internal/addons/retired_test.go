package addons

import (
	"context"
	"fmt"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

func TestCheckRetiredProducts(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := apiextensionsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	db := &v1alpha1.Database{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "project"}}
	credential := &v1alpha1.RegistryCredential{ObjectMeta: metav1.ObjectMeta{Name: "robot", Namespace: "project"}}
	cnpg := &v1alpha1.Addon{ObjectMeta: metav1.ObjectMeta{Name: CNPG}, Spec: v1alpha1.AddonSpec{Enabled: true}}
	setting := &v1alpha1.Setting{ObjectMeta: metav1.ObjectMeta{Name: "database.enabled"}, Spec: v1alpha1.SettingSpec{Value: "true"}}
	inventory := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: inventoryName(Registry), Namespace: release.SystemNamespace},
		Data:       map[string]string{inventoryKey: `[{"kind":"Deployment","name":"harbor-core"}]`},
	}
	nativeCluster := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1",
		"kind":       "Cluster",
		"metadata":   map[string]any{"name": "orders", "namespace": "external-project"},
	}}
	legacy := []v1alpha1.ReleaseComponent{{Name: CNPG}, {Name: PerconaPS}, {Name: Registry}}
	tests := []struct {
		name       string
		object     client.Object
		crd        string
		components []v1alpha1.ReleaseComponent
		want       string
	}{
		{name: "empty source"},
		{name: "legacy retained", object: db, components: legacy},
		{name: "database resource", object: db, crd: "databases." + v1alpha1.GroupVersion.Group, want: "still has Database resources"},
		{name: "registry credential", object: credential, crd: "registrycredentials." + v1alpha1.GroupVersion.Group, want: "still has RegistryCredential resources"},
		{name: "CNPG cluster in another namespace", object: nativeCluster, crd: "clusters.postgresql.cnpg.io", want: "still has Cluster resources"},
		{name: "enabled addon", object: cnpg, want: "cnpg, which is still enabled"},
		{name: "managed database enabled", object: setting, want: "database.enabled is \"true\""},
		{name: "harbor inventory", object: inventory, want: "registry, which still has an applied inventory"},
		{name: "database claim", object: &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "db-data", Namespace: v1alpha1.DatabasePlatformNamespace},
		}, want: "still holds volume claims"},
		{name: "harbor deployment", object: &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "harbor-registry", Namespace: "bedrock-registry"},
		}, want: "bedrock-registry/harbor-registry exists"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if tt.object != nil {
				builder.WithObjects(tt.object)
			}
			if tt.crd != "" {
				builder.WithObjects(&apiextensionsv1.CustomResourceDefinition{
					ObjectMeta: metav1.ObjectMeta{Name: tt.crd},
				})
			}
			err := CheckRetiredProducts(context.Background(), builder.Build(), "", v1alpha1.ReleaseSpec{Components: tt.components})
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, want %q", err, tt.want)
			}
		})
	}
	t.Run("existing CRD cannot be listed", func(t *testing.T) {
		crd := &apiextensionsv1.CustomResourceDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: "clusters.postgresql.cnpg.io"},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(crd).WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return fmt.Errorf("list denied")
			},
		}).Build()
		if err := CheckRetiredProducts(context.Background(), c, "", v1alpha1.ReleaseSpec{}); err == nil || !strings.Contains(err.Error(), "list denied") {
			t.Fatalf("got %v, want list denied", err)
		}
	})
	t.Run("lean-to-lean upgrades leave independent workloads alone", func(t *testing.T) {
		source := &v1alpha1.Release{
			ObjectMeta: metav1.ObjectMeta{Name: "v0.6.0", Generation: 1},
			Spec:       v1alpha1.ReleaseSpec{Components: []v1alpha1.ReleaseComponent{{Name: "bedrock"}}},
			Status: v1alpha1.ReleaseStatus{Conditions: []metav1.Condition{
				{Type: v1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: "Embedded", ObservedGeneration: 1},
			}},
		}
		crd := &apiextensionsv1.CustomResourceDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: "clusters.postgresql.cnpg.io"},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(source, crd, nativeCluster).Build()
		if err := CheckRetiredProducts(context.Background(), c, source.Name, v1alpha1.ReleaseSpec{}); err != nil {
			t.Fatal(err)
		}
		source.Status.Conditions[0].ObservedGeneration = 0
		c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(source, crd, nativeCluster).Build()
		if err := CheckRetiredProducts(context.Background(), c, source.Name, v1alpha1.ReleaseSpec{}); err == nil || !strings.Contains(err.Error(), "still has Cluster resources") {
			t.Fatalf("got %v, want refusal with unverified source inventory", err)
		}
	})
}
