package registry

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/internal/objectstorage"
	"github.com/cloudyfolks-io/bedrock/internal/platform"
	"github.com/cloudyfolks-io/bedrock/internal/testenv"
)

func TestAPIServerCapsTheBucketOfTheRegistry(t *testing.T) {
	ctx := t.Context()
	config := testenv.Start(t, testenv.Options{CRDPaths: testenv.CRDPaths()})
	api, err := client.NewWithWatch(config, client.Options{Scheme: testScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var asked []string
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		query := r.URL.Query()
		asked = append(asked, strings.Join([]string{r.Method, r.URL.Path, query.Get("uid"), query.Get("bucket"), query.Get("enabled"), query.Get("max-size")}, " "))
		_, _ = io.WriteString(w, "")
	}))
	t.Cleanup(gateway.Close)
	state := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: StateConfigMap}}
	create(t, api, namespace("rook-ceph", ""), namespace(Namespace, ""), state)
	reconciler := &PlatformReconciler{Client: api, Endpoint: gateway.URL}
	ensure := func(size, reason string, calls ...string) {
		t.Helper()
		mu.Lock()
		asked = nil
		mu.Unlock()
		got, err := reconciler.ensureCap(ctx, "images", size)
		if got != reason || (err == nil) != (reason == "") {
			t.Fatalf("cap %q: %q %v", size, got, err)
		}
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(asked, calls) {
			t.Fatalf("cap %q asked %q, want %q", size, asked, calls)
		}
	}
	// Without a cap there is nothing to do, and no admin user to make.
	ensure("", "")
	ensure("1Gi", "StorePending")

	user := &unstructured.Unstructured{}
	user.SetGroupVersionKind(platform.StoreUserObject(objectstorage.Store(), objectstorage.AdminUserName, nil).GroupVersionKind())
	if err := api.Get(ctx, client.ObjectKey{Namespace: "rook-ceph", Name: objectstorage.AdminUserName}, user); err != nil {
		t.Fatal(err)
	}
	user.Object["status"] = map[string]any{"phase": "Ready"}
	if err := api.Status().Update(ctx, user); err != nil {
		if err := api.Update(ctx, user); err != nil {
			t.Fatal(err)
		}
	}
	create(t, api, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph", Name: platform.StoreUserSecretName(objectstorage.Store(), objectstorage.AdminUserName)},
		Data:       map[string][]byte{"AccessKey": []byte("a"), "SecretKey": []byte("s")},
	})
	set := "PUT /admin/bucket bedrock-registry images true 1073741824"
	ensure("1Gi", "", set)
	// The quota is set again each time: a store that lost it gets it back.
	ensure("1Gi", "", set)
	ensure("", "", "PUT /admin/bucket bedrock-registry images false ")
	ensure("", "")
}
