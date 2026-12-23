package registry

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
	"github.com/cloudyfolks-io/bedrock/internal/registry/token"
	"github.com/cloudyfolks-io/bedrock/internal/registry/tokenserver"
)

func addon(enabled bool) *platformv1.Addon {
	return &platformv1.Addon{ObjectMeta: metav1.ObjectMeta{Name: addons.Registry, Generation: 1}, Spec: platformv1.AddonSpec{Enabled: enabled}}
}

func setting(name, value string) *platformv1.Setting {
	return &platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: platformv1.SettingSpec{Value: value}}
}

func counting() *bytes.Reader {
	raw := make([]byte, 1<<12)
	for i := range raw {
		raw[i] = byte(i / ed25519.SeedSize)
	}
	return bytes.NewReader(raw)
}

func TestRotateKeysKeepsEverySignerTrusted(t *testing.T) {
	random := counting()
	first, changed, err := rotateKeys(nil, "", "pending-request", random)
	if err != nil || !changed || len(first[KeyCurrent]) != ed25519.SeedSize || len(first[KeyNext]) != ed25519.SeedSize || first[KeyPrevious] != nil {
		t.Fatalf("first keys %v, changed %t: %v", first, changed, err)
	}
	if same, changed, err := rotateKeys(first, "pending-request", "pending-request", random); err != nil || changed || !bytes.Equal(same[KeyCurrent], first[KeyCurrent]) {
		t.Fatalf("a handled request rotated again: %t %v", changed, err)
	}
	second, changed, err := rotateKeys(first, "pending-request", "again", random)
	if err != nil || !changed {
		t.Fatalf("no rotation: %v", err)
	}
	if !bytes.Equal(second[KeyPrevious], first[KeyCurrent]) || !bytes.Equal(second[KeyCurrent], first[KeyNext]) ||
		bytes.Equal(second[KeyNext], first[KeyNext]) || bytes.Equal(second[KeyNext], first[KeyCurrent]) {
		t.Fatalf("rotation %v -> %v", first, second)
	}
	// The key that signs after the rotation was already published before it.
	before, err := trustOf(first)
	if err != nil {
		t.Fatal(err)
	}
	var published jose.JSONWebKeySet
	if err := json.Unmarshal(before, &published); err != nil {
		t.Fatal(err)
	}
	signer := ed25519.NewKeyFromSeed(second[KeyCurrent]).Public().(ed25519.PublicKey)
	found := false
	for _, key := range published.Keys {
		found = found || signer.Equal(key.Key)
	}
	if !found {
		t.Fatal("the new signing key was not in the JWKS that the registries had loaded")
	}
	damaged := map[string][]byte{KeyCurrent: []byte("short"), KeyNext: first[KeyNext]}
	if healed, changed, err := rotateKeys(damaged, "", "", random); err != nil || !changed || len(healed[KeyCurrent]) != ed25519.SeedSize {
		t.Fatalf("a damaged key was kept: %v %v", healed, err)
	}
	if _, _, err := rotateKeys(nil, "", "", bytes.NewReader(make([]byte, 64))); err == nil {
		t.Fatal("a repeating random source must be refused")
	}
	if _, _, err := rotateKeys(nil, "", "", bytes.NewReader(nil)); err == nil {
		t.Fatal("an empty random source must be refused")
	}
}

func rolledOut(name, hash string) *appsv1.Deployment {
	replicas := int32(2)
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: name, Generation: 1},
		Spec: appsv1.DeploymentSpec{Replicas: &replicas, Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{AnnotationJWKS: hash, "kept": "yes"}},
		}},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 2, UpdatedReplicas: 2, AvailableReplicas: 2},
	}
}

func TestPlatformMakesKeysAndRotatesOnlyAfterTheRollout(t *testing.T) {
	ctx := t.Context()
	cluster := fakeCluster(t, nil, addon(true), setting(hostSetting, "registry.example.com"))
	reconciler := &PlatformReconciler{Client: cluster, Random: counting()}
	keys := func() (corev1.Secret, string) {
		t.Helper()
		var secret corev1.Secret
		if err := cluster.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: KeysSecret}, &secret); err != nil {
			t.Fatal(err)
		}
		var trust corev1.ConfigMap
		if err := cluster.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: JWKSConfigMap}, &trust); err != nil {
			t.Fatal(err)
		}
		want, err := trustOf(secret.Data)
		if err != nil || trust.Data[JWKSFile] != string(want) {
			t.Fatalf("the JWKS does not match the keys: %v", err)
		}
		if strings.Contains(trust.Data[JWKSFile], `"d"`) {
			t.Fatal("the ConfigMap holds private key material")
		}
		return secret, trustHash(want)
	}
	// The store has no CRD here: every other object must exist all the same.
	jwks, waits := reconciler.ensureKeys(ctx, "")
	if waits != nil || len(jwks) == 0 {
		t.Fatal(waits)
	}
	if err := reconciler.ensureHTTPSecret(ctx); err != nil {
		t.Fatal(err)
	}
	var shared corev1.Secret
	if err := cluster.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: HTTPSecret}, &shared); err != nil || len(shared.Data[HTTPSecretKey]) != 64 {
		t.Fatalf("HTTP secret %q: %v", shared.Data[HTTPSecretKey], err)
	}
	if err := reconciler.ensureHTTPSecret(ctx); err != nil {
		t.Fatal(err)
	}
	var again corev1.Secret
	if err := cluster.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: HTTPSecret}, &again); err != nil || !bytes.Equal(again.Data[HTTPSecretKey], shared.Data[HTTPSecretKey]) {
		t.Fatal("the HTTP secret changed: every replica must share it")
	}
	first, hash := keys()

	// Registries that have not loaded the JWKS yet hold a rotation back.
	stale := rolledOut("registry", "older")
	if err := cluster.Create(ctx, stale); err != nil {
		t.Fatal(err)
	}
	if _, waits := reconciler.ensureKeys(ctx, "rotate-1"); !errors.Is(waits, errRotationWaits) {
		t.Fatalf("a rotation ran before the rollout: %v", waits)
	}
	if held, _ := keys(); !bytes.Equal(held.Data[KeyCurrent], first.Data[KeyCurrent]) {
		t.Fatal("the signing key changed while a registry still ran with an older JWKS")
	}
	if err := reconciler.restartOnTrustChange(ctx, jwks); err != nil {
		t.Fatal(err)
	}
	var stamped appsv1.Deployment
	if err := cluster.Get(ctx, client.ObjectKeyFromObject(stale), &stamped); err != nil {
		t.Fatal(err)
	}
	if got := stamped.Spec.Template.Annotations; got[AnnotationJWKS] != hash || got["kept"] != "yes" {
		t.Fatalf("pod annotations %v", got)
	}
	rotatedJWKS, waits := reconciler.ensureKeys(ctx, "rotate-1")
	if waits != nil {
		t.Fatal(waits)
	}
	second, _ := keys()
	if !bytes.Equal(second.Data[KeyCurrent], first.Data[KeyNext]) || !bytes.Equal(second.Data[KeyPrevious], first.Data[KeyCurrent]) ||
		second.Annotations[AnnotationRotate] != "rotate-1" {
		t.Fatal("the rotation did not promote the next key")
	}
	var set jose.JSONWebKeySet
	if err := json.Unmarshal(rotatedJWKS, &set); err != nil || len(set.Keys) != 3 {
		t.Fatalf("want current, next and previous in the JWKS: %s", rotatedJWKS)
	}
	if _, waits := reconciler.ensureKeys(ctx, "rotate-1"); waits != nil {
		t.Fatal(waits)
	}
	if third, _ := keys(); !bytes.Equal(third.Data[KeyCurrent], second.Data[KeyCurrent]) {
		t.Fatal("a handled rotation request rotated again")
	}
}

func TestPlatformReportsTheMissingStore(t *testing.T) {
	ctx := t.Context()
	cluster := fakeCluster(t, nil, addon(true), setting(hostSetting, "registry.example.com"))
	reconciler := &PlatformReconciler{Client: cluster, Random: counting()}
	if _, err := reconciler.Reconcile(ctx, ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	var live platformv1.Addon
	if err := cluster.Get(ctx, client.ObjectKey{Name: addons.Registry}, &live); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(live.Status.Conditions, ConditionRuntime)
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != "StorePending" {
		t.Fatalf("condition %+v", condition)
	}
	for _, key := range []client.ObjectKey{{Namespace: Namespace, Name: KeysSecret}, {Namespace: Namespace, Name: HTTPSecret}} {
		if err := cluster.Get(ctx, key, &corev1.Secret{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := cluster.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: StoreIdentity}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("a store Secret without a ready store user: %v", err)
	}

	off := fakeCluster(t, nil, addon(false))
	if _, err := (&PlatformReconciler{Client: off}).Reconcile(ctx, ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	if err := off.Get(ctx, client.ObjectKey{Name: Namespace}, &corev1.Namespace{}); !apierrors.IsNotFound(err) {
		t.Fatalf("a disabled addon made its namespace: %v", err)
	}
}

// bucketOf serves the object listing of the bucket with these keys in it.
func bucketOf(t *testing.T, keys *[]string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/bedrock-registry" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "<Error><Code>NoSuchBucket</Code></Error>")
			return
		}
		_, _ = io.WriteString(w, "<ListBucketResult>")
		for _, key := range *keys {
			if strings.HasPrefix(key, r.URL.Query().Get("prefix")) {
				_, _ = io.WriteString(w, "<Contents><Key>"+key+"</Key><Size>1</Size></Contents>")
			}
		}
		_, _ = io.WriteString(w, "</ListBucketResult>")
	}))
	t.Cleanup(server.Close)
	return server
}

func storeSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: StoreIdentity},
		Data:       map[string][]byte{StoreAccessKey: []byte("access"), StoreSecretKey: []byte("secret")},
	}
}

func newRegistryReconciler(t *testing.T, cluster client.Client, keys ...string) *RegistryReconciler {
	t.Helper()
	return &RegistryReconciler{Client: cluster, S3: &s3.Client{}, Endpoint: bucketOf(t, &keys).URL}
}

func reconcileRegistry(t *testing.T, cluster client.Client, ns, name string) registryv1.Registry {
	t.Helper()
	request := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}
	if _, err := newRegistryReconciler(t, cluster).Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	var live registryv1.Registry
	if err := cluster.Get(t.Context(), request.NamespacedName, &live); err != nil {
		t.Fatal(err)
	}
	return live
}

func TestRegistryGetsAReadablePath(t *testing.T) {
	quota := int64(5)
	plain := &registryv1.Registry{ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: "images", UID: "reg-a", Generation: 1}}
	legacy := &registryv1.Registry{ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: "legacy", UID: "reg-l", Generation: 1},
		Spec: registryv1.RegistryProjectSpec{QuotaGB: &quota, Retention: &registryv1.RegistryRetention{}, Webhook: &registryv1.RegistryWebhook{URL: "https://hooks.example.com"}}}
	cluster := fakeCluster(t, nil, namespace("acme", "ns-a"), plain, legacy, storeSecret(), addon(true), setting(hostSetting, "registry.example.com"))

	live := reconcileRegistry(t, cluster, "acme", "images")
	if live.Status.Path != "acme/images" || live.Status.Host != "registry.example.com" {
		t.Fatalf("status %+v", live.Status)
	}
	if !commonv1.IsConditionTrue(live.Status.Conditions, commonv1.ConditionReady) || !commonv1.IsConditionTrue(live.Status.Conditions, ConditionSpecSupported) {
		t.Fatalf("conditions %+v", live.Status.Conditions)
	}
	live = reconcileRegistry(t, cluster, "acme", "legacy")
	unsupported := meta.FindStatusCondition(live.Status.Conditions, ConditionSpecSupported)
	if unsupported == nil || unsupported.Status != metav1.ConditionFalse || unsupported.Reason != reasonUnsupported ||
		unsupported.Message != "the registry does not enforce: quotaGB, retention, webhook" {
		t.Fatalf("condition %+v", unsupported)
	}

	disabled := fakeCluster(t, nil, namespace("acme", "ns-a"), plain.DeepCopy(), addon(false), setting(hostSetting, "registry.example.com"))
	live = reconcileRegistry(t, disabled, "acme", "images")
	ready := meta.FindStatusCondition(live.Status.Conditions, commonv1.ConditionReady)
	if ready == nil || ready.Reason != reasonNotAvailable || live.Status.Host != "" || live.Status.Path != "" {
		t.Fatalf("status with the addon off: %+v", live.Status)
	}
}

func TestRegistryTakesNoPathThatHoldsImages(t *testing.T) {
	const left = "hosted/docker/registry/v2/repositories/acme/images/app/_layers/sha256/abc/link"
	object := func(ns, name string) *registryv1.Registry {
		return &registryv1.Registry{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID("reg-" + ns + name), Generation: 1}}
	}
	cluster := fakeCluster(t, nil, object("acme", "images"), object("acme", "imag"), object("seed", "images"), object("mirrors", "images"),
		storeSecret(), addon(true), setting(hostSetting, "registry.example.com"))
	keys := []string{left}
	reconciler := &RegistryReconciler{Client: cluster, S3: &s3.Client{}, Endpoint: bucketOf(t, &keys).URL}
	state := func(ns, name string) (string, string) {
		t.Helper()
		key := types.NamespacedName{Namespace: ns, Name: name}
		if _, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
		var live registryv1.Registry
		if err := cluster.Get(t.Context(), key, &live); err != nil {
			t.Fatal(err)
		}
		ready := meta.FindStatusCondition(live.Status.Conditions, commonv1.ConditionReady)
		if ready == nil {
			t.Fatalf("%s/%s has no Ready condition", ns, name)
		}
		return ready.Reason, live.Status.Path
	}
	for _, tt := range []struct{ ns, name, reason, path string }{
		{"acme", "images", reasonPathNotEmpty, ""},
		// A name that is the start of another name owns nothing of it.
		{"acme", "imag", reasonReady, "acme/imag"},
		{"seed", "images", reasonNamespaceReserved, ""},
		{"mirrors", "images", reasonNamespaceReserved, ""},
	} {
		if reason, path := state(tt.ns, tt.name); reason != tt.reason || path != tt.path {
			t.Errorf("%s/%s: reason %q, path %q", tt.ns, tt.name, reason, path)
		}
	}
	keys = nil
	if reason, path := state("acme", "images"); reason != reasonReady || path != "acme/images" {
		t.Fatalf("after a purge: reason %q, path %q", reason, path)
	}
	// Its own images do not take the path away again.
	keys = []string{left}
	if reason, path := state("acme", "images"); reason != reasonReady || path != "acme/images" {
		t.Fatalf("with its own images: reason %q, path %q", reason, path)
	}

	// A pass on an old copy, from before the path was set, must not remove it.
	var current registryv1.Registry
	name := types.NamespacedName{Namespace: "acme", Name: "images"}
	if err := cluster.Get(t.Context(), name, &current); err != nil {
		t.Fatal(err)
	}
	old := current.DeepCopy()
	old.Status, old.ResourceVersion = registryv1.RegistryStatus{}, "1"
	reconciler.Client = interceptor.NewClient(cluster.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if registry, ok := obj.(*registryv1.Registry); ok {
				old.DeepCopyInto(registry)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	if _, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: name}); !apierrors.IsConflict(err) {
		t.Fatalf("a pass on an old copy: %v", err)
	}
	if err := cluster.Get(t.Context(), name, &current); err != nil || current.Status.Path != "acme/images" {
		t.Fatalf("status %+v: %v", current.Status, err)
	}
}

func TestRegistryTakesNoPathThatLeavesNoRoomForARepository(t *testing.T) {
	fits, long := strings.Repeat("a", maxPathLength-len("acme/")), strings.Repeat("b", maxPathLength-len("acme/")+1)
	object := func(name string) *registryv1.Registry {
		return &registryv1.Registry{ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: name, Generation: 1}}
	}
	cluster := fakeCluster(t, nil, object(fits), object(long), storeSecret(), addon(true), setting(hostSetting, "registry.example.com"))
	if live := reconcileRegistry(t, cluster, "acme", fits); live.Status.Path != "acme/"+fits {
		t.Fatalf("status %+v", live.Status)
	}
	live := reconcileRegistry(t, cluster, "acme", long)
	ready := meta.FindStatusCondition(live.Status.Conditions, commonv1.ConditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != reasonPathTooLong || live.Status.Path != "" {
		t.Fatalf("status %+v", live.Status)
	}
}

func TestRegistryTakesItsPathWhenNoEarlierTokenLives(t *testing.T) {
	created := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	name := types.NamespacedName{Namespace: "acme", Name: "images"}
	cluster := fakeCluster(t, nil, &registryv1.Registry{ObjectMeta: metav1.ObjectMeta{Namespace: name.Namespace, Name: name.Name, CreationTimestamp: metav1.NewTime(created)}},
		storeSecret(), addon(true), setting(hostSetting, "registry.example.com"))
	reconciler := newRegistryReconciler(t, cluster)
	at := func(age time.Duration) (ctrl.Result, registryv1.Registry) {
		t.Helper()
		reconciler.Now = func() time.Time { return created.Add(age) }
		result, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: name})
		if err != nil {
			t.Fatal(err)
		}
		var live registryv1.Registry
		if err := cluster.Get(t.Context(), name, &live); err != nil {
			t.Fatal(err)
		}
		return result, live
	}
	// The last moment at which a token from before the Registry passes.
	result, live := at(token.MaxAge)
	ready := meta.FindStatusCondition(live.Status.Conditions, commonv1.ConditionReady)
	if ready == nil || ready.Reason != reasonPathPending || live.Status.Path != "" || result.RequeueAfter != pathDelay-token.MaxAge {
		t.Fatalf("status %+v, requeue %v", live.Status, result.RequeueAfter)
	}
	if _, live := at(pathDelay); live.Status.Path != "acme/images" {
		t.Fatalf("status %+v", live.Status)
	}
}

func TestRegistryWaitsForTheStore(t *testing.T) {
	plain := func() *registryv1.Registry {
		return &registryv1.Registry{ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: "images", UID: "reg-a", Generation: 1}}
	}
	for name, objects := range map[string][]client.Object{
		"no store user": nil,
		"no bucket":     {storeSecret(), setting(bucketSetting, "other-bucket")},
	} {
		cluster := fakeCluster(t, nil, append(objects, plain(), addon(true), setting(hostSetting, "registry.example.com"))...)
		live := reconcileRegistry(t, cluster, "acme", "images")
		ready := meta.FindStatusCondition(live.Status.Conditions, commonv1.ConditionReady)
		if ready == nil || ready.Reason != reasonStorePending || live.Status.Path != "" {
			t.Errorf("%s: status %+v", name, live.Status)
		}
	}
}

func reconcileCredential(t *testing.T, cluster client.Client, random io.Reader, ns, name string) registryv1.RegistryCredential {
	t.Helper()
	request := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}
	if _, err := (&CredentialReconciler{Client: cluster, Random: random}).Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	var live registryv1.RegistryCredential
	if err := cluster.Get(t.Context(), request.NamespacedName, &live); client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	}
	return live
}

func TestCredentialIssuesARobotLoginThatTheDirectoryAccepts(t *testing.T) {
	ctx := t.Context()
	credential := &registryv1.RegistryCredential{
		ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: "ci", UID: "cred-a", Generation: 1},
		Spec:       registryv1.RegistryCredentialSpec{RegistryRef: registryv1.RegistryReference{Name: "images"}, Permission: "pushPull"},
	}
	cluster := fakeCluster(t, nil, namespace("acme", "ns-a"), registry("acme", "images", "reg-a"), credential, addon(true),
		setting(hostSetting, "registry.example.com"), setting(cacheHostSetting, "mirror.example.com"), setting("registry.cache-upstream", "https://registry-1.docker.io"))
	random := counting()
	login := func() corev1.Secret {
		t.Helper()
		var secret corev1.Secret
		if err := cluster.Get(ctx, client.ObjectKey{Namespace: "acme", Name: "ci-docker"}, &secret); err != nil {
			t.Fatal(err)
		}
		return secret
	}
	accepted := func(password []byte) error {
		_, err := (&Directory{Reader: cluster, Reviews: cluster}).Authenticate(ctx, "robot+acme+ci", string(password))
		return err
	}

	live := reconcileCredential(t, cluster, random, "acme", "ci")
	if live.Status.Username != "robot+acme+ci" || live.Status.SecretName != "ci-docker" || !commonv1.IsConditionTrue(live.Status.Conditions, commonv1.ConditionReady) {
		t.Fatalf("status %+v", live.Status)
	}
	first := login()
	var config struct {
		Auths map[string]struct{ Username, Password, Auth string }
	}
	if err := json.Unmarshal(first.Data[dockerConfigKey], &config); err != nil {
		t.Fatal(err)
	}
	if first.Type != corev1.SecretTypeDockerConfigJson || len(first.Data["password"]) != 43 || len(config.Auths) != 2 ||
		config.Auths["registry.example.com"].Password != string(first.Data["password"]) || config.Auths["mirror.example.com"].Username != "robot+acme+ci" {
		t.Fatalf("login Secret %v", config)
	}
	if !metav1.IsControlledBy(&first, &live) {
		t.Fatal("the login Secret must go with its credential")
	}
	if err := accepted(first.Data["password"]); err != nil {
		t.Fatal(err)
	}
	var digest corev1.Secret
	if err := cluster.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: verifierName("cred-a")}, &digest); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(digest.Data[verifierKey], first.Data["password"]) || len(digest.Data) != 1 {
		t.Fatal("the registry namespace must hold a digest only")
	}

	// Nothing changes while the login is current.
	reconcileCredential(t, cluster, random, "acme", "ci")
	if again := login(); !bytes.Equal(again.Data["password"], first.Data["password"]) {
		t.Fatal("a steady pass rotated the password")
	}

	// A Project cannot choose its own password.
	chosen := login()
	chosen.Data["password"] = []byte("password")
	if err := cluster.Update(ctx, &chosen); err != nil {
		t.Fatal(err)
	}
	if err := accepted([]byte("password")); !errors.Is(err, tokenserver.ErrUnauthenticated) {
		t.Fatalf("a self-chosen password logged in: %v", err)
	}
	reconcileCredential(t, cluster, random, "acme", "ci")
	second := login()
	if bytes.Equal(second.Data["password"], first.Data["password"]) || string(second.Data["password"]) == "password" {
		t.Fatal("a tampered Secret did not get a new password")
	}
	if err := accepted(first.Data["password"]); !errors.Is(err, tokenserver.ErrUnauthenticated) {
		t.Fatalf("the replaced password still logs in: %v", err)
	}
	if err := accepted(second.Data["password"]); err != nil {
		t.Fatal(err)
	}

	// A reset request gives a new password once.
	live = reconcileCredential(t, cluster, random, "acme", "ci")
	live.Annotations = map[string]string{AnnotationReset: "2"}
	if err := cluster.Update(ctx, &live); err != nil {
		t.Fatal(err)
	}
	live = reconcileCredential(t, cluster, random, "acme", "ci")
	third := login()
	if bytes.Equal(third.Data["password"], second.Data["password"]) || live.Status.SecretReset != "2" {
		t.Fatalf("no reset: status %+v", live.Status)
	}
	reconcileCredential(t, cluster, random, "acme", "ci")
	if again := login(); !bytes.Equal(again.Data["password"], third.Data["password"]) {
		t.Fatal("a handled reset rotated again")
	}

	// Deleting the credential revokes the login before the object goes.
	if err := cluster.Delete(ctx, &live); err != nil {
		t.Fatal(err)
	}
	reconcileCredential(t, cluster, random, "acme", "ci")
	if err := cluster.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: verifierName("cred-a")}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the digest outlived its credential: %v", err)
	}
	if err := cluster.Get(ctx, client.ObjectKeyFromObject(credential), &registryv1.RegistryCredential{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the finalizer was not removed: %v", err)
	}
	if err := accepted(third.Data["password"]); !errors.Is(err, tokenserver.ErrUnauthenticated) {
		t.Fatalf("a deleted credential logs in: %v", err)
	}
}

func TestCredentialIsNotReadyWhileItsRegistryHasNoPath(t *testing.T) {
	unclaimed := registry("acme", "images", "reg-a")
	unclaimed.Status = registryv1.RegistryStatus{}
	cluster := fakeCluster(t, nil, namespace("acme", "ns-a"), unclaimed, storeSecret(), addon(true), setting(hostSetting, "registry.example.com"),
		&registryv1.RegistryCredential{
			ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: "ci", UID: "cred-a", Generation: 1},
			Spec:       registryv1.RegistryCredentialSpec{RegistryRef: registryv1.RegistryReference{Name: "images"}, Permission: "pull"},
		})
	request := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "acme", Name: "ci"}}
	result, err := (&CredentialReconciler{Client: cluster}).Reconcile(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	var live registryv1.RegistryCredential
	if err := cluster.Get(t.Context(), request.NamespacedName, &live); err != nil {
		t.Fatal(err)
	}
	ready := meta.FindStatusCondition(live.Status.Conditions, commonv1.ConditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != reasonRegistryPending || result.RequeueAfter != pendingRequeue {
		t.Fatalf("status %+v, requeue %v", live.Status, result.RequeueAfter)
	}
	reconcileRegistry(t, cluster, "acme", "images")
	if live = reconcileCredential(t, cluster, counting(), "acme", "ci"); !commonv1.IsConditionTrue(live.Status.Conditions, commonv1.ConditionReady) || live.Status.SecretName == "" {
		t.Fatalf("status after the path: %+v", live.Status)
	}
}

func TestCredentialWaitsAndNeverTakesAForeignSecret(t *testing.T) {
	ctx := t.Context()
	credential := func(name, target string) *registryv1.RegistryCredential {
		return &registryv1.RegistryCredential{
			ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: name, UID: types.UID("cred-" + name), Generation: 1},
			Spec:       registryv1.RegistryCredentialSpec{RegistryRef: registryv1.RegistryReference{Name: target}, Permission: "pull"},
		}
	}
	foreign := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: "taken-docker"}, Data: map[string][]byte{"password": []byte("mine")}}
	cluster := fakeCluster(t, nil, namespace("acme", "ns-a"), registry("acme", "images", "reg-a"), foreign,
		credential("taken", "images"), credential("lost", "missing"), addon(true), setting(hostSetting, "registry.example.com"))
	for name, reason := range map[string]string{"taken": reasonSecretNameTaken, "lost": reasonRegistryMissing} {
		live := reconcileCredential(t, cluster, counting(), "acme", name)
		ready := meta.FindStatusCondition(live.Status.Conditions, commonv1.ConditionReady)
		if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != reason || live.Status.SecretName != "" {
			t.Errorf("%s: status %+v", name, live.Status)
		}
		if err := cluster.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: verifierName("cred-" + name)}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
			t.Errorf("%s: a digest without a login: %v", name, err)
		}
	}
	var kept corev1.Secret
	if err := cluster.Get(ctx, client.ObjectKeyFromObject(foreign), &kept); err != nil || string(kept.Data["password"]) != "mine" {
		t.Fatalf("the foreign Secret changed: %v", err)
	}

	off := fakeCluster(t, nil, namespace("acme", "ns-a"), registry("acme", "images", "reg-a"), credential("ci", "images"), addon(false))
	live := reconcileCredential(t, off, counting(), "acme", "ci")
	if ready := meta.FindStatusCondition(live.Status.Conditions, commonv1.ConditionReady); ready == nil || ready.Reason != reasonNotAvailable {
		t.Fatalf("status with the addon off: %+v", live.Status)
	}
}
