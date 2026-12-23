package registry

import (
	"context"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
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
	for _, object := range setup {
		if err := api.Create(ctx, object); err != nil {
			t.Fatal(err)
		}
	}
	var before registryv1.Registry
	if err := api.Get(ctx, name, &before); err != nil {
		t.Fatal(err)
	}
	keys := []string{repositoriesPrefix + "paths-acme/images/app/_layers/link"}
	reconciler := &RegistryReconciler{Client: api, S3: &s3.Client{}, Endpoint: bucketOf(t, &keys).URL,
		// Past the wait of a new Registry.
		Now: func() time.Time { return time.Now().Add(pathDelay) }}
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
