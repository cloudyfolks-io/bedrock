package registry

import (
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
	"github.com/cloudyfolks-io/bedrock/internal/testenv"
)

// mirrorStore is the part of an object store and of its admin API that the
// mirrors use.
type mirrorStore struct {
	mu      sync.Mutex
	keys    []string
	buckets []string
	quotas  []string
	uploads map[string]time.Time
}

func (s *mirrorStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	query := r.URL.Query()
	switch {
	case strings.HasPrefix(r.URL.Path, "/admin/"):
		s.quotas = append(s.quotas, query.Get("uid")+" "+query.Get("bucket")+" "+query.Get("max-size"))
	case r.Method == http.MethodPut:
		s.buckets = append(s.buckets, strings.Trim(r.URL.Path, "/"))
	case query.Has("uploads"):
		_, _ = io.WriteString(w, "<ListMultipartUploadsResult>")
		for key, initiated := range s.uploads {
			if strings.HasPrefix(key, query.Get("prefix")) {
				_, _ = io.WriteString(w, "<Upload><Key>"+key+"</Key><UploadId>1</UploadId><Initiated>"+initiated.UTC().Format(time.RFC3339)+"</Initiated></Upload>")
			}
		}
		_, _ = io.WriteString(w, "</ListMultipartUploadsResult>")
	case r.Method == http.MethodDelete && query.Has("uploadId"):
		_, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		delete(s.uploads, key)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && query.Has("delete"):
		var request struct {
			Objects []struct{ Key string } `xml:"Object"`
		}
		_ = xml.NewDecoder(r.Body).Decode(&request)
		for _, object := range request.Objects {
			s.keys = slices.DeleteFunc(s.keys, func(key string) bool { return key == object.Key })
		}
		_, _ = io.WriteString(w, "<DeleteResult></DeleteResult>")
	default:
		_, _ = io.WriteString(w, "<ListBucketResult>")
		for _, key := range s.keys {
			if strings.HasPrefix(key, query.Get("prefix")) {
				_, _ = io.WriteString(w, "<Contents><Key>"+key+"</Key><Size>1</Size></Contents>")
			}
		}
		_, _ = io.WriteString(w, "</ListBucketResult>")
	}
}

func (s *mirrorStore) held() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.keys)
}

// readyStoreUser stands in for Rook.
func readyStoreUser(t *testing.T, api client.Client, name string) {
	t.Helper()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph", Name: "rook-ceph-object-user-bedrock-rgw-" + name},
		Data:       map[string][]byte{"AccessKey": []byte("access-" + name), "SecretKey": []byte("secret-" + name)},
	}
	create(t, api, secret)
	user := &unstructured.Unstructured{}
	user.SetGroupVersionKind(schema.GroupVersionKind{Group: "ceph.rook.io", Version: "v1", Kind: "CephObjectStoreUser"})
	if err := api.Get(t.Context(), client.ObjectKey{Namespace: "rook-ceph", Name: name}, user); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(user.Object, "Ready", "status", "phase"); err != nil {
		t.Fatal(err)
	}
	if err := api.Status().Update(t.Context(), user); err != nil {
		t.Fatal(err)
	}
}

func TestAPIServerRunsOneCacheForEachRegistryMirror(t *testing.T) {
	ctx := t.Context()
	config := testenv.Start(t, testenv.Options{CRDPaths: testenv.CRDPaths()})
	api, err := client.New(config, client.Options{Scheme: testScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	store := &mirrorStore{}
	server := httptest.NewServer(store)
	t.Cleanup(server.Close)
	cluster := &platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName}, Spec: platformv1.ClusterSpec{API: platformv1.APISpec{VIP: "10.0.0.10"}}}
	state := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: StateConfigMap}}
	create(t, api, namespace("rook-ceph", ""), namespace(Namespace, ""), addon(true), setting(hostSetting, "registry.example.com"),
		setting("egress.http-proxy", "http://proxy.example.com:3128"), cluster, state)
	cluster.Status.Version = "v1.0.0"
	if err := api.Status().Update(ctx, cluster); err != nil {
		t.Fatal(err)
	}

	mirrorOf := func(name, upstream string) *registryv1.RegistryMirror {
		return &registryv1.RegistryMirror{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: registryv1.RegistryMirrorSpec{Upstream: upstream}}
	}
	for name, invalid := range map[string]*registryv1.RegistryMirror{
		"a name with a dot":       mirrorOf("ghcr.io", "ghcr.io"),
		"a long name":             mirrorOf(strings.Repeat("a", 41), "ghcr.io"),
		"an upstream with a path": mirrorOf("path", "ghcr.io/org"),
		"an alias of Docker Hub":  mirrorOf("hub", "registry-1.docker.io"),
		"a plain url": func() *registryv1.RegistryMirror {
			m := mirrorOf("plain", "ghcr.io")
			m.Spec.URL = "http://ghcr.io"
			return m
		}(),
		"a short ttl": func() *registryv1.RegistryMirror {
			m := mirrorOf("short", "ghcr.io")
			m.Spec.TTL = &metav1.Duration{Duration: time.Minute}
			return m
		}(),
	} {
		if err := api.Create(ctx, invalid, client.DryRunAll); !apierrors.IsInvalid(err) {
			t.Errorf("%s: %v", name, err)
		}
	}

	hub := mirrorOf("dockerhub", "docker.io")
	create(t, api, hub)
	if hub.Spec.TTL == nil || hub.Spec.TTL.Duration != 168*time.Hour {
		t.Fatalf("ttl %v", hub.Spec.TTL)
	}
	// The older one wins an upstream, and the API gives times in seconds.
	time.Sleep(1100 * time.Millisecond)
	second := mirrorOf("another", "docker.io")
	private := mirrorOf("private", "registry.internal.example.com")
	private.Spec.CredentialsSecretRef = &registryv1.RegistryMirrorSecretRef{Name: "private-login"}
	private.Spec.CABundle = "-----BEGIN CERTIFICATE-----\n"
	create(t, api, second, private)

	reconciler := &MirrorReconciler{Client: api, S3: &s3.Client{}, Endpoint: server.URL, Release: "v1.0.0", Image: "registry:test"}
	reconcile := func(name string) registryv1.RegistryMirror {
		t.Helper()
		if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}}); err != nil {
			t.Fatal(err)
		}
		var live registryv1.RegistryMirror
		if err := api.Get(ctx, client.ObjectKey{Name: name}, &live); client.IgnoreNotFound(err) != nil {
			t.Fatal(err)
		}
		return live
	}
	wants := func(live registryv1.RegistryMirror, reason, endpoint string) {
		t.Helper()
		ready := meta.FindStatusCondition(live.Status.Conditions, commonv1.ConditionReady)
		if ready == nil || ready.Reason != reason || live.Status.Endpoint != endpoint {
			t.Fatalf("%s: status %+v, want %s %q", live.Name, live.Status, reason, endpoint)
		}
	}
	const endpoint = "registry.example.com/mirrors/dockerhub"
	wants(reconcile("dockerhub"), "StorePending", endpoint)
	readyStoreUser(t, api, MirrorStoreIdentity)
	// The cap of the bucket needs the admin user.
	reconcile("dockerhub")
	readyStoreUser(t, api, "bedrock-admin")
	wants(reconcile("dockerhub"), reasonRolloutPending, endpoint)
	if !slices.Contains(store.buckets, "bedrock-registry-mirrors") || !slices.Contains(store.quotas, MirrorStoreIdentity+" bedrock-registry-mirrors 107374182400") {
		t.Fatalf("buckets %v, quotas %v", store.buckets, store.quotas)
	}

	workload := client.ObjectKey{Namespace: Namespace, Name: "mirror-dockerhub"}
	var deployment appsv1.Deployment
	var configuration corev1.ConfigMap
	var policy networkingv1.NetworkPolicy
	for _, object := range []client.Object{&deployment, &configuration, &corev1.Service{}, &policy} {
		if err := api.Get(ctx, workload, object); err != nil {
			t.Fatal(err)
		}
	}
	rendered := configuration.Data["config.yml"]
	for _, want := range []string{"remoteurl: https://registry-1.docker.io", "ttl: 168h0m0s", "rootdirectory: /dockerhub/" + string(hub.UID), "bucket: bedrock-registry-mirrors"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("configuration lacks %q:\n%s", want, rendered)
		}
	}
	env := map[string]corev1.EnvVar{}
	for _, variable := range deployment.Spec.Template.Spec.Containers[0].Env {
		env[variable.Name] = variable
	}
	if env[StoreAccessKey].ValueFrom.SecretKeyRef.Name != MirrorStoreIdentity || env["HTTPS_PROXY"].Value != "http://proxy.example.com:3128" ||
		!strings.Contains(env["NO_PROXY"].Value, ".svc") || env["REGISTRY_PROXY_PASSWORD"].ValueFrom != nil {
		t.Fatalf("env %+v", env)
	}
	// Only the gate reaches the port of the images.
	first := policy.Spec.Ingress[0]
	if len(policy.Spec.Ingress) != 2 || len(first.From) != 1 || first.From[0].PodSelector.MatchLabels["app"] != "registry-gate" || first.Ports[0].Port.IntValue() != 5000 {
		t.Fatalf("policy %+v", policy.Spec)
	}
	for _, peer := range policy.Spec.Ingress[1].From {
		if peer.IPBlock == nil || policy.Spec.Ingress[1].Ports[0].Port.IntValue() != 5001 {
			t.Fatalf("policy %+v", policy.Spec)
		}
	}
	// A fetch that stopped leaves parts that nothing else removes.
	stale, running := "dockerhub/"+string(hub.UID)+"/stale", "dockerhub/"+string(hub.UID)+"/running"
	store.uploads = map[string]time.Time{stale: time.Now().Add(-25 * time.Hour), running: time.Now()}
	before := deployment.ResourceVersion
	reconcile("dockerhub")
	if _, kept := store.uploads[running]; !kept || len(store.uploads) != 1 {
		t.Fatalf("uploads %v", store.uploads)
	}
	if err := api.Get(ctx, workload, &deployment); err != nil || deployment.ResourceVersion != before {
		t.Fatalf("a second pass wrote the Deployment: %v", err)
	}
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: deployment.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
	if err := api.Status().Update(ctx, &deployment); err != nil {
		t.Fatal(err)
	}
	wants(reconcile("dockerhub"), reasonReady, endpoint)

	wants(reconcile("another"), reasonUpstreamTaken, "")
	if err := api.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: "mirror-another"}, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Fatalf("a second mirror of one upstream runs: %v", err)
	}

	wants(reconcile("private"), reasonSecretMissing, "")
	login := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: "private-login"},
		Data:       map[string][]byte{"url": []byte("https://registry.internal.example.com"), "username": []byte("u"), "password": []byte("p")},
	}
	create(t, api, login)
	// A Secret of another type is none: whoever writes a mirror would send it
	// to an address of their choice.
	wants(reconcile("private"), reasonSecretMissing, "")
	if err := api.Delete(ctx, login); err != nil {
		t.Fatal(err)
	}
	login.ResourceVersion, login.Type = "", MirrorSecretType
	login.Data["url"] = []byte("https://elsewhere.example.com")
	create(t, api, login)
	wants(reconcile("private"), reasonSecretMissing, "")
	login.Data["url"] = []byte("https://registry.internal.example.com/")
	if err := api.Update(ctx, login); err != nil {
		t.Fatal(err)
	}
	wants(reconcile("private"), reasonRolloutPending, "registry.example.com/mirrors/private")
	if err := api.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: "mirror-private"}, &deployment); err != nil {
		t.Fatal(err)
	}
	spec, _ := json.Marshal(deployment.Spec.Template.Spec)
	for _, want := range []string{`"name":"REGISTRY_PROXY_PASSWORD","valueFrom":{"secretKeyRef":{"name":"private-login","key":"password"}}`, `"name":"SSL_CERT_DIR"`} {
		if !strings.Contains(string(spec), want) {
			t.Errorf("pod lacks %s: %s", want, spec)
		}
	}
	var live registryv1.RegistryMirror
	if err := api.Get(ctx, client.ObjectKey{Name: "private"}, &live); err != nil {
		t.Fatal(err)
	}
	open := live.DeepCopy()
	open.Spec.CredentialsSecretRef = nil
	if err := api.Update(ctx, open); !apierrors.IsInvalid(err) {
		t.Fatalf("a mirror lost its login and kept its cache: %v", err)
	}

	// A deleted mirror frees its upstream and leaves nothing in the bucket.
	store.keys = []string{"dockerhub/" + string(hub.UID) + "/docker/registry/v2/a", "private/" + string(live.UID) + "/b"}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: "mirror-dockerhub-1", Labels: map[string]string{mirrorLabel: "dockerhub"}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "registry", Image: "registry:test"}}},
	}
	create(t, api, pod)
	if err := api.Delete(ctx, hub); err != nil {
		t.Fatal(err)
	}
	if live := reconcile("dockerhub"); live.Name == "" || len(store.held()) != 2 {
		t.Fatalf("purged while a Pod runs: %v", store.held())
	}
	if err := api.Delete(ctx, pod, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	if live := reconcile("dockerhub"); live.Name != "" {
		t.Fatalf("the mirror stays: %+v", live.Status)
	}
	if held := store.held(); len(held) != 1 || !strings.HasPrefix(held[0], "private/") {
		t.Fatalf("bucket %v", held)
	}
	if err := api.Get(ctx, workload, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Fatalf("deployment of a deleted mirror: %v", err)
	}
	wants(reconcile("another"), reasonRolloutPending, "registry.example.com/mirrors/another")

	// The add-on goes off: no mirror runs.
	var addonObject platformv1.Addon
	if err := api.Get(ctx, client.ObjectKey{Name: "registry"}, &addonObject); err != nil {
		t.Fatal(err)
	}
	addonObject.Spec.Enabled = false
	if err := api.Update(ctx, &addonObject); err != nil {
		t.Fatal(err)
	}
	wants(reconcile("private"), reasonNotAvailable, "")
	var deployments appsv1.DeploymentList
	if err := api.List(ctx, &deployments, client.InNamespace(Namespace), client.HasLabels{mirrorLabel}); err != nil {
		t.Fatal(err)
	}
	for _, item := range deployments.Items {
		if item.Name == "mirror-private" {
			t.Fatal("a mirror runs while the add-on is off")
		}
	}
	for _, name := range []string{"another", "private"} {
		if err := api.Delete(ctx, mirrorOf(name, "x.example.com")); err != nil {
			t.Fatal(err)
		}
		reconcile(name)
	}
}
