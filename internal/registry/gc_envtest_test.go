package registry

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"

	"github.com/cloudyfolks-io/bedrock/internal/ssa"
	"github.com/cloudyfolks-io/bedrock/internal/testenv"
)

// The read-only fields have a manager of their own: the apply of the workloads
// keeps them, and an empty apply removes only them.
func TestAPIServerAddsAndRemovesTheReadOnlyFields(t *testing.T) {
	ctx := t.Context()
	config := testenv.Start(t, testenv.Options{CRDPaths: testenv.CRDPaths()})
	api, err := client.New(config, client.Options{Scheme: testScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	create(t, api, namespace(Namespace, ""))
	deployment := hostedDeployment(t)
	t.Cleanup(func() { _ = api.Delete(context.Background(), deployment) })
	workload := func() {
		t.Helper()
		if err := ssa.Apply(ctx, api, hostedDeployment(t), fieldManager); err != nil {
			t.Fatal(err)
		}
	}
	live := func() appsv1.Deployment {
		t.Helper()
		var found appsv1.Deployment
		if err := api.Get(ctx, client.ObjectKeyFromObject(deployment), &found); err != nil {
			t.Fatal(err)
		}
		return found
	}
	readOnly := corev1.EnvVar{Name: readOnlyEnv, Value: readOnlyValue}
	workload()
	before := live()
	reconciler := &PlatformReconciler{Client: api}
	if err := reconciler.setReadOnly(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	workload()
	got := live().Spec.Template
	if !slices.Contains(got.Spec.Containers[0].Env, readOnly) || got.Annotations[AnnotationReadOnly] != "one" ||
		len(got.Spec.Containers[0].Env) != len(before.Spec.Template.Spec.Containers[0].Env)+1 {
		t.Fatalf("template %+v", got)
	}
	if err := reconciler.setReadOnly(ctx, ""); err != nil {
		t.Fatal(err)
	}
	after := live()
	if _, marked := after.Spec.Template.Annotations[AnnotationReadOnly]; marked || slices.Contains(after.Spec.Template.Spec.Containers[0].Env, readOnly) ||
		len(after.Spec.Template.Spec.Containers) != 1 || after.Spec.Template.Spec.Containers[0].Image != before.Spec.Template.Spec.Containers[0].Image {
		t.Fatalf("template %+v", after.Spec.Template)
	}

	// The Job is one that the API server takes.
	job := collectorJob("registry:test")
	if err := api.Create(ctx, job, client.DryRunAll); err != nil {
		t.Fatal(err)
	}
}

// createGateRights creates the named kinds of the manifest of the gate.
func createGateRights(t *testing.T, api client.Client, kinds ...string) {
	t.Helper()
	file, err := os.Open(filepath.Join("..", "..", "manifests", "addons", "registry", "10-gate-rbac.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	decoder := yaml.NewYAMLOrJSONDecoder(file, 4096)
	for {
		object := &unstructured.Unstructured{}
		if err := decoder.Decode(object); err != nil {
			break
		}
		if slices.Contains(kinds, object.GetKind()) {
			create(t, api, object)
		}
	}
}

// The gate reads the state through a cache, with the rights of its manifest.
func TestAPIServerLetsTheGateReadWhetherWritesAreBlocked(t *testing.T) {
	ctx := t.Context()
	config := testenv.Start(t, testenv.Options{CRDPaths: testenv.CRDPaths()})
	api, err := client.New(config, client.Options{Scheme: testScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	create(t, api, namespace(Namespace, ""))
	createGateRights(t, api, "Role", "RoleBinding")
	state := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: StateConfigMap}}
	if err := client.IgnoreAlreadyExists(api.Create(ctx, state)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = api.Delete(context.Background(), state) })

	asGate := rest.CopyConfig(config)
	asGate.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:" + Namespace + ":registry-gate"}
	objects, err := cluster.New(asGate, func(options *cluster.Options) {
		options.Scheme = testScheme(t)
		options.Cache.ByObject = GateCache()
	})
	if err != nil {
		t.Fatal(err)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- objects.Start(ctx) }()
	blocked := WritesBlocked(objects.GetClient())
	for _, want := range []bool{false, true, false} {
		var writes any
		if want {
			writes = writesBlocked
		}
		if err := mergeState(ctx, api, map[string]any{writesKey: writes}); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			got, err := blocked(ctx)
			if err == nil && got == want {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the gate reads %t, want %t: %v", got, want, err)
			}
		}
	}
}
