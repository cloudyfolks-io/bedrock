package operator

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
	sigyaml "sigs.k8s.io/yaml"

	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/testenv"
)

var errRecordedOnly = errors.New("the informer is only recorded")

type informerRecorder struct {
	cache.Cache
	scheme    *runtime.Scheme
	mu        sync.Mutex
	requested map[schema.GroupVersionKind]bool
	// typed holds the kinds that a controller caches as whole objects,
	// not only their metadata.
	typed map[schema.GroupVersionKind]bool
}

func (r *informerRecorder) record(obj client.Object) error {
	gvk, err := apiutil.GVKForObject(obj, r.scheme)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requested[gvk] = true
	if _, metadata := obj.(*metav1.PartialObjectMetadata); !metadata {
		r.typed[gvk] = true
	}
	return nil
}

func (r *informerRecorder) GetInformer(_ context.Context, obj client.Object, _ ...cache.InformerGetOption) (cache.Informer, error) {
	if err := r.record(obj); err != nil {
		return nil, err
	}
	return nil, errRecordedOnly
}

func (r *informerRecorder) GetInformerForKind(_ context.Context, gvk schema.GroupVersionKind, _ ...cache.InformerGetOption) (cache.Informer, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requested[gvk] = true
	r.typed[gvk] = true
	return nil, errRecordedOnly
}

func (r *informerRecorder) IndexField(_ context.Context, obj client.Object, _ string, _ client.IndexerFunc) error {
	return r.record(obj)
}

func (r *informerRecorder) kinds() []schema.GroupVersionKind {
	out := make([]schema.GroupVersionKind, 0, len(r.requested))
	for gvk := range r.requested {
		out = append(out, gvk)
	}
	return out
}

type recordingManager struct {
	ctrl.Manager
	informers *informerRecorder
	runnables *[]manager.Runnable
}

func (m recordingManager) GetCache() cache.Cache { return m.informers }

func (m recordingManager) GetFieldIndexer() client.FieldIndexer { return m.informers }

func (m recordingManager) GetRESTMapper() meta.RESTMapper {
	return servedMapper{m.Manager.GetRESTMapper()}
}

func (m recordingManager) Add(runnable manager.Runnable) error {
	*m.runnables = append(*m.runnables, runnable)
	return nil
}

type namespacedSecrets struct{ meta.RESTMapper }

func (m namespacedSecrets) RESTMapping(kind schema.GroupKind, versions ...string) (*meta.RESTMapping, error) {
	if kind == (schema.GroupKind{Kind: "Secret"}) {
		return &meta.RESTMapping{Resource: schema.GroupVersionResource{Version: "v1", Resource: "secrets"}, GroupVersionKind: schema.GroupVersionKind{Version: "v1", Kind: "Secret"}, Scope: meta.RESTScopeNamespace}, nil
	}
	// The Pod cache has a field selector, so the manager asks about Pods
	// at once too.
	if kind == (schema.GroupKind{Kind: "Pod"}) {
		return &meta.RESTMapping{Resource: schema.GroupVersionResource{Version: "v1", Resource: "pods"}, GroupVersionKind: schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, Scope: meta.RESTScopeNamespace}, nil
	}
	return m.RESTMapper.RESTMapping(kind, versions...)
}

type servedMapper struct{ meta.RESTMapper }

func (servedMapper) RESTMapping(schema.GroupKind, ...string) (*meta.RESTMapping, error) {
	return &meta.RESTMapping{}, nil
}

func cachedKindsOfTheOperator(t *testing.T) []schema.GroupVersionKind {
	kinds, _ := cachedKindsAndTypedOfTheOperator(t)
	return kinds
}

func cachedKindsAndTypedOfTheOperator(t *testing.T) ([]schema.GroupVersionKind, map[schema.GroupVersionKind]bool) {
	t.Helper()
	scheme, err := Scheme()
	if err != nil {
		t.Fatal(err)
	}
	opts := managerOptions(scheme)
	opts.LeaderElection = false
	opts.Metrics = server.Options{BindAddress: "0"}
	opts.Controller = config.Controller{SkipNameValidation: ptr.To(true)}
	cfg := &rest.Config{Host: "https://127.0.0.1:1"}
	// The Secret cache is limited to one namespace, so the manager asks
	// the mapper at once whether Secrets are namespaced.
	opts.MapperProvider = func(cfg *rest.Config, httpClient *http.Client) (meta.RESTMapper, error) {
		mapper, err := apiutil.NewDynamicRESTMapper(cfg, httpClient)
		return namespacedSecrets{mapper}, err
	}
	mgr, err := ctrl.NewManager(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	informers := &informerRecorder{Cache: mgr.GetCache(), scheme: scheme, requested: map[schema.GroupVersionKind]bool{}, typed: map[schema.GroupVersionKind]bool{}}
	var runnables []manager.Runnable
	if err := setupControllers(recordingManager{Manager: mgr, informers: informers, runnables: &runnables}, cfg, rbacBundle(t)); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	var running sync.WaitGroup
	for _, runnable := range runnables {
		running.Add(1)
		go func() {
			defer running.Done()
			_ = runnable.Start(ctx)
		}()
	}
	time.Sleep(2 * time.Second)
	stop()
	running.Wait()
	informers.mu.Lock()
	defer informers.mu.Unlock()
	return informers.kinds(), maps.Clone(informers.typed)
}

func committedOperatorRole(t *testing.T) rbacv1.ClusterRole {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "manifests", "90-bedrock", "operator-rbac.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var role rbacv1.ClusterRole
	if err := sigyaml.Unmarshal(body, &role); err != nil {
		t.Fatal(err)
	}
	return role
}

func vendoredCRDPlurals(t *testing.T) map[schema.GroupKind]string {
	t.Helper()
	var objects []*unstructured.Unstructured
	for _, dir := range testenv.CRDPaths() {
		files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			body, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			object := &unstructured.Unstructured{}
			if err := sigyaml.Unmarshal(body, &object.Object); err != nil {
				t.Fatal(err)
			}
			objects = append(objects, object)
		}
	}
	return crdPlurals(objects)
}

func TestEveryKindThatTheControllersCacheHasListAndWatchInTheOperatorRole(t *testing.T) {
	cached, typed := cachedKindsAndTypedOfTheOperator(t)
	for _, anchor := range []schema.GroupVersionKind{
		{Group: "bedrock.cloudyfolks.io", Version: "v1alpha1", Kind: "Network"},
		{Group: "bedrock.cloudyfolks.io", Version: "v1alpha1", Kind: "VirtualMachine"},
		{Group: "bedrock.cloudyfolks.io", Version: "v1alpha1", Kind: "Container"},
		{Group: "bedrock.cloudyfolks.io", Version: "v1alpha1", Kind: "ObjectStorageBucket"},
		{Group: "bedrock.cloudyfolks.io", Version: "v1alpha1", Kind: "KubernetesCluster"},
		{Group: "bedrock.cloudyfolks.io", Version: "v1alpha1", Kind: "Addon"},
		{Version: "v1", Kind: "Pod"},
		{Version: "v1", Kind: "Namespace"},
		{Version: "v1", Kind: "Secret"},
	} {
		if !slices.Contains(cached, anchor) {
			t.Fatalf("the real setup did not register %s: %v", anchor, cached)
		}
	}
	role := committedOperatorRole(t)
	plurals := vendoredCRDPlurals(t)
	for _, gvk := range cached {
		if gvk.GroupKind() == (schema.GroupKind{Kind: "Secret"}) {
			// Only the fencing controller watches Secrets, for the BMC
			// credentials: their metadata, in bedrock-system, under the
			// namespaced operator Role. No controller caches Secret data.
			if typed[gvk] {
				t.Error("a controller caches whole Secrets: the operator watches only the metadata of the BMC Secrets")
			}
			secretCacheIsTheSystemNamespace(t)
			continue
		}
		resource := resourceOf(gvk.GroupKind(), plurals)
		for _, verb := range []string{"list", "watch"} {
			if !allows(role, gvk.Group, resource, verb) {
				t.Errorf("a controller caches %s, and the generated operator role lacks %s on %s/%s (run the release rbac command)", gvk, verb, gvk.Group, resource)
			}
		}
	}
}

func secretCacheIsTheSystemNamespace(t *testing.T) {
	t.Helper()
	scheme, err := Scheme()
	if err != nil {
		t.Fatal(err)
	}
	for obj, by := range managerOptions(scheme).Cache.ByObject {
		if _, ok := obj.(*corev1.Secret); ok {
			if _, ok := by.Namespaces[release.SystemNamespace]; !ok || len(by.Namespaces) != 1 {
				t.Fatalf("the Secret cache must be limited to %s: %v", release.SystemNamespace, by.Namespaces)
			}
			role, _ := leaderElectionAccess()
			grants := func(verb string) bool {
				return slices.ContainsFunc(role.Rules, func(rule rbacv1.PolicyRule) bool {
					return slices.Contains(rule.Resources, "secrets") && slices.Contains(rule.Verbs, verb)
				})
			}
			if !grants("list") || !grants("watch") {
				t.Fatalf("the namespaced operator Role must grant list and watch on secrets: %+v", role.Rules)
			}
			return
		}
	}
	t.Fatal("a controller watches Secrets, and the manager does not limit the Secret cache to one namespace: it would list every Secret of the cluster")
}
