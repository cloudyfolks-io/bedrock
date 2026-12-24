package registry

import (
	"context"
	"crypto/ed25519"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory/inventorytest"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
	"github.com/cloudyfolks-io/bedrock/internal/testenv"
)

func TestMain(m *testing.M) { testenv.Main(m) }

func TestAPIServerGivesAPathOnlyWhenNothingIsUnderIt(t *testing.T) {
	ctx := t.Context()
	config := testenv.Start(t, testenv.Options{CRDPaths: testenv.CRDPaths()})
	api, err := client.NewWithWatch(config, client.Options{Scheme: testScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	name := types.NamespacedName{Namespace: "paths-acme", Name: "images"}
	setup := []client.Object{namespace(name.Namespace, ""), namespace(Namespace, "")}
	setup = append(setup, storeSecret(), addon(true), setting(hostSetting, "registry.example.com"),
		&registryv1.Registry{ObjectMeta: metav1.ObjectMeta{Namespace: name.Namespace, Name: name.Name}})
	create(t, api, setup...)
	var before registryv1.Registry
	if err := api.Get(ctx, name, &before); err != nil {
		t.Fatal(err)
	}
	keys := []string{repositoriesPrefix + "paths-acme/images/app/_layers/link"}
	reconciler := &RegistryReconciler{Client: api, S3: &s3.Client{}, Endpoint: bucketOf(t, &keys).URL}
	// The login of a user whom the API server would let delete the Registry.
	access := &reviews{
		tokens:  map[string]authenticationv1.UserInfo{"token-owner": {Username: "olga"}},
		allowed: map[string][]string{"olga": {"delete registries paths-acme/images"}},
	}
	directory := &Directory{Reader: api, Reviews: interceptor.NewClient(api, interceptor.Funcs{Create: access.create})}
	check := func(reason, path, permission string) {
		t.Helper()
		if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: name}); err != nil {
			t.Fatal(err)
		}
		var live registryv1.Registry
		if err := api.Get(ctx, name, &live); err != nil {
			t.Fatal(err)
		}
		ready := meta.FindStatusCondition(live.Status.Conditions, commonv1.ConditionReady)
		if ready == nil || ready.Reason != reason || live.Status.Path != path {
			t.Fatalf("status %+v, want reason %s and path %q", live.Status, reason, path)
		}
		identity, err := directory.Authenticate(ctx, "olga", "token-owner")
		if err != nil {
			t.Fatal(err)
		}
		if got := permissions(t, identity, "paths-acme/images"); got[0] != permission {
			t.Fatalf("the login holds %q, want %q", got[0], permission)
		}
	}
	check(reasonPathNotEmpty, "", "")
	keys = nil
	check(reasonReady, "paths-acme/images", "manage")

	reconciler.Client = interceptor.NewClient(api, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if registry, ok := obj.(*registryv1.Registry); ok {
				before.DeepCopyInto(registry)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	keys = []string{repositoriesPrefix + "paths-acme/images/app/_layers/link"}
	if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: name}); !apierrors.IsConflict(err) {
		t.Fatalf("a pass on an old copy: %v", err)
	}
}

func TestAPIServerRunsTheRegistryWorkloadsWhileTheAddonIsOn(t *testing.T) {
	ctx := t.Context()
	paths := append(testenv.CRDPaths(), filepath.Join("..", "..", "charts", "traefik", "crds", "traefik.io_ingressroutes.yaml"))
	config := testenv.Start(t, testenv.Options{CRDPaths: paths})
	api, err := client.NewWithWatch(config, client.Options{Scheme: testScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	cluster := &platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName}, Spec: platformv1.ClusterSpec{API: platformv1.APISpec{VIP: "10.0.0.10"}}}
	object := addon(true)
	create(t, api, namespace("rook-ceph", ""), object, setting(hostSetting, "registry.example.com"), cluster)
	reconciler := &PlatformReconciler{Client: api, S3: &s3.Client{}, Release: "v1.0.0", Image: "registry:test", GateImage: "bedrock:test"}
	reconcile := func() {
		t.Helper()
		if _, err := reconciler.Reconcile(ctx, ctrl.Request{}); err != nil {
			t.Fatal(err)
		}
	}
	deployments := func() map[string]appsv1.Deployment {
		t.Helper()
		var list appsv1.DeploymentList
		if err := api.List(ctx, &list, client.InNamespace(Namespace)); err != nil {
			t.Fatal(err)
		}
		found := map[string]appsv1.Deployment{}
		for _, item := range list.Items {
			found[item.Name] = item
		}
		return found
	}

	// The workloads do not change while the cluster runs another release.
	reconcile()
	if found := deployments(); len(found) != 0 {
		t.Fatalf("workloads before the cluster settled: %v", found)
	}
	cluster.Status.Version = "v1.0.0"
	if err := api.Status().Update(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	// A route that cannot be applied leaves no registry open to the pods.
	reconciler.Client = interceptor.NewClient(api, interceptor.Funcs{Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
		if object, ok := obj.(interface{ GetKind() string }); ok && object.GetKind() == "IngressRoute" {
			return &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "traefik.io", Kind: "IngressRoute"}}
		}
		return c.Apply(ctx, obj, opts...)
	}})
	reconcile()
	if err := api.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: "registry"}, &networkingv1.NetworkPolicy{}); err != nil {
		t.Fatalf("policy after a route that failed to apply: %v", err)
	}
	reconciler.Client = api
	reconcile()
	// One apply holds both conditions: a second one would remove the first.
	var reported platformv1.Addon
	if err := api.Get(ctx, client.ObjectKeyFromObject(object), &reported); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{ConditionRuntime, ConditionGarbageCollection} {
		if meta.FindStatusCondition(reported.Status.Conditions, kind) == nil {
			t.Fatalf("no condition %s: %+v", kind, reported.Status.Conditions)
		}
	}
	found := deployments()
	if len(found) != 2 || found["registry"].Spec.Template.Spec.Containers[0].Image != "registry:test" ||
		found["registry-gate"].Spec.Template.Spec.Containers[0].Image != "bedrock:test" {
		t.Fatalf("deployments %v", found)
	}
	for _, key := range []struct {
		object client.Object
		name   string
	}{{&corev1.Service{}, "registry-gate"}, {&corev1.ConfigMap{}, "registry"}, {&networkingv1.NetworkPolicy{}, "registry"}, {&policyv1.PodDisruptionBudget{}, "registry"}} {
		if err := api.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: key.name}, key.object); err != nil {
			t.Fatal(err)
		}
	}

	// An apply of the same objects writes nothing, or the watch on the
	// Deployments would never rest.
	reconcile()
	for name, again := range deployments() {
		if again.ResourceVersion != found[name].ResourceVersion {
			t.Fatalf("a second pass wrote Deployment %s", name)
		}
	}
	found = deployments()

	// A changed field that Bedrock sets is applied over.
	edited := found["registry"]
	edited.Spec.Template.Spec.Containers[0].Image = "someone/else:1"
	if err := api.Update(ctx, &edited); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if image := deployments()["registry"].Spec.Template.Spec.Containers[0].Image; image != "registry:test" {
		t.Fatalf("image after a hand edit %q", image)
	}

	// The roll is pending until every Deployment reports its replicas.
	pending := func() []string {
		t.Helper()
		values, err := settings.Effective(ctx, api)
		if err != nil {
			t.Fatal(err)
		}
		waits, _, err := reconciler.ensureWorkloads(ctx, values, "hash")
		if err != nil {
			t.Fatal(err)
		}
		return waits
	}
	if waits := pending(); len(waits) != 2 {
		t.Fatalf("pending %v", waits)
	}
	for _, item := range deployments() {
		replicas := *item.Spec.Replicas
		item.Status = appsv1.DeploymentStatus{ObservedGeneration: item.Generation, Replicas: replicas, UpdatedReplicas: replicas, ReadyReplicas: replicas, AvailableReplicas: replicas}
		if err := api.Status().Update(ctx, &item); err != nil {
			t.Fatal(err)
		}
	}
	if waits := pending(); len(waits) != 0 {
		t.Fatalf("pending after the roll %v", waits)
	}

	if err := api.Get(ctx, client.ObjectKeyFromObject(object), object); err != nil {
		t.Fatal(err)
	}
	object.Spec.Enabled = false
	if err := api.Update(ctx, object); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if found := deployments(); len(found) != 0 {
		t.Fatalf("deployments of a disabled add-on: %v", found)
	}
	if err := api.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: "registry"}, &networkingv1.NetworkPolicy{}); !apierrors.IsNotFound(err) {
		t.Fatalf("policy of a disabled add-on: %v", err)
	}
	if err := api.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: KeysSecret}, &corev1.Secret{}); err != nil {
		t.Fatalf("the keys must stay: %v", err)
	}
}

// create makes objects that other tests of the package make too, and removes
// them again: all tests share one control plane.
func create(t *testing.T, api client.Client, objects ...client.Object) {
	t.Helper()
	for _, object := range objects {
		err := api.Create(t.Context(), object)
		if apierrors.IsAlreadyExists(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, isNamespace := object.(*corev1.Namespace); !isNamespace {
			t.Cleanup(func() { _ = api.Delete(context.Background(), object) })
		}
	}
}

// The controller runs in a manager here: the API server sets the deletion
// time and the generation, and the gate only writes its ConfigMap.
func TestAPIServerShowsWhatARegistryHoldsAndRemovesItWithIt(t *testing.T) {
	ctx := t.Context()
	config := testenv.Start(t, testenv.Options{CRDPaths: testenv.CRDPaths()})
	api, err := client.New(config, client.Options{Scheme: testScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	bucket := inventorytest.New(t)
	const ns = "usage-acme"
	object := func(name string) *registryv1.Registry {
		return &registryv1.Registry{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
	}
	state := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: StateConfigMap}}
	// The two registries share this limit.
	create(t, api, namespace(ns, ""), namespace(Namespace, ""), storeSecret(), addon(true), setting(hostSetting, "registry.example.com"), state,
		project("usage", "acme", "10"))

	mgr, err := ctrl.NewManager(config, ctrl.Options{Scheme: testScheme(t), Metrics: metricsserver.Options{BindAddress: "0"}})
	if err != nil {
		t.Fatal(err)
	}
	// The wait for the tokens is over at once.
	later := func() time.Time { return time.Now().Add(tokenDrain) }
	seed := make([]byte, ed25519.SeedSize)
	jwks, err := trustOf(map[string][]byte{KeyCurrent: seed})
	if err != nil {
		t.Fatal(err)
	}
	create(t, api, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: KeysSecret}, Data: map[string][]byte{KeyCurrent: seed}})
	gate := &fakeGate{t: t, bucket: bucket, jwks: jwks}
	gateServer := httptest.NewServer(gate)
	t.Cleanup(gateServer.Close)
	reconciler := &RegistryReconciler{Client: mgr.GetClient(), S3: &s3.Client{}, Endpoint: bucket.URL, Now: later, Gate: gateServer.URL}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	run, stop := context.WithCancel(ctx)
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(run) }()
	t.Cleanup(func() {
		stop()
		if err := <-stopped; err != nil {
			t.Error(err)
		}
	})

	until := func(what string, check func() bool) {
		t.Helper()
		for deadline := time.Now().Add(time.Minute); !check(); time.Sleep(100 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("still waiting until %s", what)
			}
		}
	}
	images, empty := object("images"), object("empty")
	create(t, api, images, empty)
	read := func(name string) (registryv1.Registry, error) {
		var live registryv1.Registry
		err := api.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &live)
		return live, err
	}
	until("the registry is ready", func() bool {
		live, err := read("images")
		return err == nil && live.Status.LastScanTime != nil && live.Status.Path == ns+"/images"
	})

	imageIn(bucket, ns+"/images/app", "v1")
	live, err := read("images")
	if err != nil {
		t.Fatal(err)
	}
	if err := patchState(ctx, api, live.UID, "written"); err != nil {
		t.Fatal(err)
	}
	until("a written registry is read again", func() bool {
		live, err := read("images")
		return err == nil && value(live.Status.TagCount) == 1 && len(live.Status.Repositories) == 1
	})
	// Nothing wrote to the other Registry and its spec did not change.
	until("the limit is full for the other registry too", func() bool {
		live, err := read("empty")
		return err == nil && meta.IsStatusConditionTrue(live.Status.Conditions, ConditionQuotaExceeded)
	})

	// Retention: the plan first, then a cleanup on request.
	imageIn(bucket, ns+"/images/app", "v2")
	rule := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"retention":{"keepLastN":1,"retainUntagged":true,"schedule":"off"}}}`))
	if err := api.Patch(ctx, object("images"), rule); err != nil {
		t.Fatal(err)
	}
	until("the plan of the cleanup shows", func() bool {
		live, err := read("images")
		return err == nil && live.Status.NextRetention != nil && slices.Equal(live.Status.NextRetention.Remove, []string{"app:v1"})
	})
	request := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"`+AnnotationRetention+`":"now"}}}`))
	if err := api.Patch(ctx, object("images"), request); err != nil {
		t.Fatal(err)
	}
	until("the cleanup has run", func() bool {
		live, err := read("images")
		return err == nil && live.Status.LastRetention != nil && live.Status.LastRetention.RemovedTags == 1 &&
			live.Status.NextRetention.Request == "now" && value(live.Status.TagCount) == 1
	})
	expectCalls(t, gate, ns+"/images/app v1")

	for _, name := range []string{"images", "empty"} {
		if err := api.Delete(ctx, object(name)); err != nil {
			t.Fatal(err)
		}
	}
	gone := func(name string) bool {
		_, err := read(name)
		return apierrors.IsNotFound(err)
	}
	until("the empty registry is gone", func() bool { return gone("empty") })
	until("the other one says why it stays", func() bool {
		live, err := read("images")
		return err == nil && readyReason(live.Status) == reasonNotEmpty && live.Status.Path == ns+"/images" && value(live.Status.TagCount) == 1
	})
	force := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"forceDestroy":true}}`))
	if err := api.Patch(ctx, object("images"), force); err != nil {
		t.Fatal(err)
	}
	until("the images and the registry are gone", func() bool { return gone("images") })
	if left := bucket.Keys(treeKey(ns + "/images")); len(left) != 0 {
		t.Fatalf("left %q", left)
	}
	if err := api.Get(ctx, client.ObjectKeyFromObject(state), state); err != nil || len(state.Data) != 0 {
		t.Fatalf("marks of registries that are gone: %v, %v", state.Data, err)
	}

	// A namespace that is deleted takes the images along.
	const leaving = "usage-leaving"
	create(t, api, namespace(leaving, ""), &registryv1.Registry{ObjectMeta: metav1.ObjectMeta{Namespace: leaving, Name: "images"}})
	key := client.ObjectKey{Namespace: leaving, Name: "images"}
	var other registryv1.Registry
	until("the second registry has its path", func() bool { return api.Get(ctx, key, &other) == nil && other.Status.Path != "" })
	imageIn(bucket, leaving+"/images/app", "v1")
	if err := api.Delete(ctx, namespace(leaving, "")); err != nil {
		t.Fatal(err)
	}
	// Nothing runs the namespace controller of Kubernetes here.
	if err := api.Delete(ctx, &other); err != nil {
		t.Fatal(err)
	}
	until("its images are gone", func() bool {
		return apierrors.IsNotFound(api.Get(ctx, key, &other)) && len(bucket.Keys(treeKey(leaving+"/images"))) == 0
	})
}
