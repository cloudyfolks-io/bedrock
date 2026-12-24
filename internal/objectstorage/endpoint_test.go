package objectstorage

import (
	"context"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestEndpointObjectsAreEmptyWithoutAHost(t *testing.T) {
	if objects := EndpointObjects(Rules{}, "SelfSigned"); len(objects) != 0 {
		t.Fatalf("objects %+v", objects)
	}
	if names := HostingDNSNames(Rules{PublicAliases: []string{"s3.alias.test"}}); names != nil {
		t.Fatalf("names %v", names)
	}
}

func TestEndpointObjectsForOneHost(t *testing.T) {
	objects := EndpointObjects(Rules{PublicHost: "s3.example.test"}, "SelfSigned")
	if len(objects) != 3 {
		t.Fatalf("objects %+v", objects)
	}
	wantCertificate := map[string]any{
		"apiVersion": "cert-manager.io/v1",
		"kind":       "Certificate",
		"metadata": map[string]any{
			"name":      "objectstorage-public",
			"namespace": "rook-ceph",
			"labels":    map[string]any{"bedrock.cloudyfolks.io/kind": "Certificate", "bedrock.cloudyfolks.io/name": "objectstorage-public"},
		},
		"spec": map[string]any{
			"secretName": "objectstorage-public-tls",
			"dnsNames":   []any{"s3.example.test", "*.s3.example.test"},
			"issuerRef":  map[string]any{"kind": "ClusterIssuer", "name": "bedrock-ca"},
		},
	}
	wantRoute := map[string]any{
		"apiVersion": "traefik.io/v1alpha1",
		"kind":       "IngressRoute",
		"metadata": map[string]any{
			"name":      "objectstorage-public",
			"namespace": "rook-ceph",
			"labels":    map[string]any{"bedrock.cloudyfolks.io/kind": "IngressRoute", "bedrock.cloudyfolks.io/name": "objectstorage-public"},
		},
		"spec": map[string]any{
			"entryPoints": []any{"websecure"},
			"routes": []any{map[string]any{
				"match":    "(Host(`s3.example.test`) && !(Path(`/admin`) || PathPrefix(`/admin/`)))",
				"kind":     "Rule",
				"services": []any{map[string]any{"name": "rook-ceph-rgw-bedrock-rgw", "port": int64(80)}},
			}},
			"tls": map[string]any{"secretName": "objectstorage-public-tls"},
		},
	}
	if !reflect.DeepEqual(objects[0].Object, wantCertificate) {
		t.Fatalf("certificate %+v", objects[0].Object)
	}
	if !reflect.DeepEqual(objects[1].Object, wantRoute) {
		t.Fatalf("route %+v", objects[1].Object)
	}
	wantWildcard := map[string]any{
		"apiVersion": "traefik.io/v1alpha1",
		"kind":       "IngressRoute",
		"metadata": map[string]any{
			"name":      "objectstorage-public-wildcard",
			"namespace": "rook-ceph",
			"labels":    map[string]any{"bedrock.cloudyfolks.io/kind": "IngressRoute", "bedrock.cloudyfolks.io/name": "objectstorage-public-wildcard"},
		},
		"spec": map[string]any{
			"entryPoints": []any{"websecure"},
			"routes": []any{map[string]any{
				"match":    "HostRegexp(`^[a-z0-9-]+\\.s3\\.example\\.test$`)",
				"kind":     "Rule",
				"priority": int64(1),
				"services": []any{map[string]any{"name": "rook-ceph-rgw-bedrock-rgw", "port": int64(80)}},
			}},
			"tls": map[string]any{"secretName": "objectstorage-public-tls"},
		},
	}
	if !reflect.DeepEqual(objects[2].Object, wantWildcard) {
		t.Fatalf("wildcard route %+v", objects[2].Object)
	}
}

func TestEndpointObjectsAddVirtualHostRulesForEveryHost(t *testing.T) {
	rules := Rules{PublicHost: "s3.example.test", PublicAliases: []string{"s3.alias.test"}}
	objects := EndpointObjects(rules, "SelfSigned")
	names, _, _ := unstructured.NestedStringSlice(objects[0].Object, "spec", "dnsNames")
	wantNames := []string{"s3.example.test", "s3.alias.test", "*.s3.example.test", "*.s3.alias.test"}
	if !reflect.DeepEqual(names, wantNames) {
		t.Fatalf("dnsNames %v", names)
	}
	routes, _, _ := unstructured.NestedSlice(objects[1].Object, "spec", "routes")
	match := routes[0].(map[string]any)["match"]
	want := "(Host(`s3.example.test`) && !(Path(`/admin`) || PathPrefix(`/admin/`))) || (Host(`s3.alias.test`) && !(Path(`/admin`) || PathPrefix(`/admin/`)))"
	if match != want {
		t.Fatalf("match %q", match)
	}
	wildcard, _, _ := unstructured.NestedSlice(objects[2].Object, "spec", "routes")
	wantWildcard := "HostRegexp(`^[a-z0-9-]+\\.s3\\.example\\.test$`) || HostRegexp(`^[a-z0-9-]+\\.s3\\.alias\\.test$`)"
	if wildcard[0].(map[string]any)["match"] != wantWildcard || wildcard[0].(map[string]any)["priority"] != int64(1) {
		t.Fatalf("wildcard %v", wildcard)
	}
}

func TestEndpointCertificateUsesLetsEncryptWithoutWildcards(t *testing.T) {
	rules := Rules{PublicHost: "s3.example.test", PublicAliases: []string{"s3.alias.test"}}
	objects := EndpointObjects(rules, "LetsEncrypt")
	issuer, _, _ := unstructured.NestedString(objects[0].Object, "spec", "issuerRef", "name")
	names, _, _ := unstructured.NestedStringSlice(objects[0].Object, "spec", "dnsNames")
	if issuer != "letsencrypt" || !reflect.DeepEqual(names, []string{"s3.example.test", "s3.alias.test"}) {
		t.Fatalf("issuer %q names %v", issuer, names)
	}
	for _, mode := range []string{"", "Custom", "SelfSigned"} {
		got, _, _ := unstructured.NestedString(EndpointObjects(rules, mode)[0].Object, "spec", "issuerRef", "name")
		if got != "bedrock-ca" {
			t.Fatalf("mode %q gave issuer %q", mode, got)
		}
	}
}

func TestEndpointWithATLSSecretMakesNoCertificate(t *testing.T) {
	rules := Rules{PublicHost: "s3.example.test", TLSSecret: "s3-wildcard"}
	for _, mode := range []string{"LetsEncrypt", "SelfSigned"} {
		objects := EndpointObjects(rules, mode)
		if len(objects) != 2 || objects[0].GetKind() != "IngressRoute" {
			t.Fatalf("mode %q objects %+v", mode, objects)
		}
		secret, _, _ := unstructured.NestedString(objects[0].Object, "spec", "tls", "secretName")
		if secret != "s3-wildcard" {
			t.Fatalf("tls secret %q", secret)
		}
		routes, _, _ := unstructured.NestedSlice(objects[1].Object, "spec", "routes")
		if !strings.Contains(routes[0].(map[string]any)["match"].(string), "HostRegexp(") {
			t.Fatalf("no virtual-host rule: %v", routes)
		}
	}
}

func TestEndpointReconcilerKeepsAForeignCertificate(t *testing.T) {
	c, r := endpointWorld(t, map[string]string{"objectstorage.public-host": "s3.example.test", "objectstorage.tls-secret": "s3-wildcard"})
	foreign := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cert-manager.io/v1", "kind": "Certificate",
		"metadata": map[string]any{"name": "objectstorage-public", "namespace": StoreNamespace},
	}}
	if err := c.Create(context.Background(), foreign); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	if !endpointExists(t, c, "cert-manager.io/v1", "Certificate") {
		t.Fatal("a Certificate that Bedrock did not make was deleted")
	}
}

func TestParseRulesRefusesAHostThatCoversAnotherBedrockHost(t *testing.T) {
	cases := []map[string]string{
		{"objectstorage.public-host": "example.test", "registry.host": "registry.example.test"},
		{"objectstorage.public-host": "s3.example.test", "objectstorage.public-aliases": "example.test", "registry.host": "r.example.test"},
		{"objectstorage.public-host": "example.test", "registry.cache-host": "mirror.example.test"},
		{"objectstorage.public-host": "example.test", "platform.host": "example.test"},
		{"objectstorage.public-host": "example.test", "platform.host": "platform.example.test"},
		{"objectstorage.public-host": "example.test", "saxess.host": "phone.example.test"},
	}
	for _, values := range cases {
		if _, err := ParseRules(values); err == nil {
			t.Errorf("values %v were accepted", values)
		}
	}
	allowed := map[string]string{"objectstorage.public-host": "s3.example.test", "registry.host": "registry.example.test", "platform.host": "example.test"}
	if _, err := ParseRules(allowed); err != nil {
		t.Errorf("a sibling host was refused: %v", err)
	}
}

func TestHostingDNSNamesHoldTheHostTheAliasesAndTheServiceName(t *testing.T) {
	got := HostingDNSNames(Rules{PublicHost: "s3.example.test", PublicAliases: []string{"s3.alias.test"}})
	want := []string{"s3.example.test", "s3.alias.test", "rook-ceph-rgw-bedrock-rgw.rook-ceph.svc"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("names %v", got)
	}
}

func TestPublicEndpointFallsBackToTheServiceURL(t *testing.T) {
	if got := PublicEndpoint(Rules{}, "http://svc:80"); got != "http://svc:80" {
		t.Fatalf("got %q", got)
	}
	if got := PublicEndpoint(Rules{PublicHost: "s3.example.test"}, "http://svc:80"); got != "https://s3.example.test" {
		t.Fatalf("got %q", got)
	}
}

func endpointWorld(t *testing.T, values map[string]string) (client.Client, *EndpointReconciler) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := bedrockapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	builder := fake.NewClientBuilder().WithScheme(scheme)
	for key, value := range values {
		builder = builder.WithObjects(&platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: key}, Spec: platformv1.SettingSpec{Value: value}})
	}
	c := builder.Build()
	return c, &EndpointReconciler{Client: c}
}

func endpointExists(t *testing.T, c client.Client, apiVersion, kind string) bool {
	t.Helper()
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion(apiVersion)
	obj.SetKind(kind)
	err := c.Get(context.Background(), client.ObjectKey{Namespace: StoreNamespace, Name: "objectstorage-public"}, obj)
	if err != nil && !meta.IsNoMatchError(err) && client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	}
	return err == nil
}

func TestEndpointReconcilerMakesAndRemovesTheObjects(t *testing.T) {
	c, r := endpointWorld(t, map[string]string{"objectstorage.public-host": "s3.example.test"})
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	if !endpointExists(t, c, "cert-manager.io/v1", "Certificate") || !endpointExists(t, c, "traefik.io/v1alpha1", "IngressRoute") {
		t.Fatal("the objects were not made")
	}
	var setting platformv1.Setting
	if err := c.Get(context.Background(), client.ObjectKey{Name: "objectstorage.public-host"}, &setting); err != nil {
		t.Fatal(err)
	}
	setting.Spec.Value = ""
	if err := c.Update(context.Background(), &setting); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	if endpointExists(t, c, "cert-manager.io/v1", "Certificate") || endpointExists(t, c, "traefik.io/v1alpha1", "IngressRoute") {
		t.Fatal("the objects stayed")
	}
}

func TestEndpointReconcilerDeletesTheCertificateWhenATLSSecretIsSet(t *testing.T) {
	c, r := endpointWorld(t, map[string]string{"objectstorage.public-host": "s3.example.test"})
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	if !endpointExists(t, c, "cert-manager.io/v1", "Certificate") {
		t.Fatal("no certificate before the TLS secret")
	}
	setting := &platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: "objectstorage.tls-secret"}, Spec: platformv1.SettingSpec{Value: "s3-wildcard"}}
	if err := c.Create(context.Background(), setting); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	if endpointExists(t, c, "cert-manager.io/v1", "Certificate") || !endpointExists(t, c, "traefik.io/v1alpha1", "IngressRoute") {
		t.Fatal("the certificate must go and the route must stay")
	}
}

func TestEndpointReconcilerDoesNothingWithoutAHost(t *testing.T) {
	c, r := endpointWorld(t, map[string]string{})
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	if endpointExists(t, c, "cert-manager.io/v1", "Certificate") {
		t.Fatal("an object was made")
	}
}

func TestEndpointReconcilerFollowsTheTLSMode(t *testing.T) {
	c, r := endpointWorld(t, map[string]string{"objectstorage.public-host": "s3.example.test", "platform.tls-mode": "LetsEncrypt"})
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	cert := &unstructured.Unstructured{}
	cert.SetGroupVersionKind(schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"})
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: StoreNamespace, Name: "objectstorage-public"}, cert); err != nil {
		t.Fatal(err)
	}
	if issuer, _, _ := unstructured.NestedString(cert.Object, "spec", "issuerRef", "name"); issuer != "letsencrypt" {
		t.Fatalf("issuer %q", issuer)
	}
}

func TestEndpointReconcilerKeepsRunningOnABadSetting(t *testing.T) {
	_, r := endpointWorld(t, map[string]string{"objectstorage.public-host": "bad host"})
	result, err := r.Reconcile(context.Background(), ctrl.Request{})
	if err != nil || result.RequeueAfter == 0 {
		t.Fatalf("result %+v err %v", result, err)
	}
}

func TestBucketStatusShowsThePublicEndpoint(t *testing.T) {
	fresh(t)
	_, url := newFakeS3(t)
	rules := Rules{PublicHost: "s3.example.test", MaxBuckets: 100}
	r := bucketReconcilerWith(url, rules)
	accountReady(t, "acme-prod")
	createBucket(t, "acme-prod", "data", storagev1.BucketSpec{})
	settle(t, r, "acme-prod", "data")
	if got := readBucket(t, "acme-prod", "data").Status.Endpoint; got != "https://s3.example.test" {
		t.Fatalf("endpoint %q", got)
	}
}

func TestUserSecretShowsThePublicEndpoint(t *testing.T) {
	fresh(t)
	_, iamURL := newFakeIAM(t)
	r := userReconcilerAt(iamURL)
	r.Rules = rulesOf(Rules{PublicHost: "s3.example.test", MaxBuckets: 100})
	readyUser(t, r, "acme-prod", "app", storagev1.BucketUserSpec{Permission: "read"})
	secret, found := readSecret(t, "acme-prod", "app-s3")
	if !found || string(secret.Data["Endpoint"]) != "https://s3.example.test" {
		t.Fatalf("secret %+v", secret)
	}
}

func TestAdminGuardHitsOnlyTheExactPathsOfThePlainHost(t *testing.T) {
	match := routeMatch(Rules{PublicHost: "s3.example.test", PublicAliases: []string{"s3.alias.test"}})
	if strings.Contains(match, "PathPrefix(`/admin`)") {
		t.Fatalf("a bare /admin prefix would block admin-logs and admin-report.csv: %s", match)
	}
	for _, part := range strings.Split(match, " || ") {
		if !strings.Contains(part, "/admin") || strings.HasPrefix(part, "HostRegexp") {
			t.Fatalf("rule %q: the guard belongs on plain Host rules only", part)
		}
	}
}

func objectNamed(objects []*unstructured.Unstructured, kind, name string) *unstructured.Unstructured {
	for _, obj := range objects {
		if obj.GetKind() == kind && obj.GetName() == name {
			return obj
		}
	}
	return nil
}

func middlewareOf(t *testing.T, c client.Client) (*unstructured.Unstructured, bool) {
	t.Helper()
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "Middleware"})
	err := c.Get(context.Background(), client.ObjectKey{Namespace: StoreNamespace, Name: "objectstorage-public-rate-limit"}, obj)
	if err != nil && client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	}
	return obj, err == nil
}

func TestEndpointObjectsRateLimitTheBothPublicRoutes(t *testing.T) {
	objects := EndpointObjects(Rules{PublicHost: "s3.example.test", RateLimitAverage: 50, RateLimitBurst: 120}, "SelfSigned")
	middleware := objectNamed(objects, "Middleware", "objectstorage-public-rate-limit")
	if middleware == nil {
		t.Fatalf("objects %+v", objects)
	}
	average, _, _ := unstructured.NestedInt64(middleware.Object, "spec", "rateLimit", "average")
	burst, _, _ := unstructured.NestedInt64(middleware.Object, "spec", "rateLimit", "burst")
	if average != 50 || burst != 120 || middleware.GetNamespace() != StoreNamespace {
		t.Fatalf("middleware %+v", middleware.Object)
	}
	for _, name := range []string{"objectstorage-public", "objectstorage-public-wildcard"} {
		route := objectNamed(objects, "IngressRoute", name)
		routes, _, _ := unstructured.NestedSlice(route.Object, "spec", "routes")
		got := routes[0].(map[string]any)["middlewares"]
		if !reflect.DeepEqual(got, []any{map[string]any{"name": "objectstorage-public-rate-limit"}}) {
			t.Errorf("%s middlewares %v", name, got)
		}
	}
}

func TestEndpointObjectsHaveNoMiddlewareWithoutARateLimit(t *testing.T) {
	objects := EndpointObjects(Rules{PublicHost: "s3.example.test"}, "SelfSigned")
	if objectNamed(objects, "Middleware", "objectstorage-public-rate-limit") != nil {
		t.Fatal("middleware made")
	}
	route := objectNamed(objects, "IngressRoute", "objectstorage-public")
	routes, _, _ := unstructured.NestedSlice(route.Object, "spec", "routes")
	if _, found := routes[0].(map[string]any)["middlewares"]; found {
		t.Fatal("route references a middleware")
	}
}

func TestEndpointReconcilerMakesTheMiddlewareFromTheSetting(t *testing.T) {
	c, r := endpointWorld(t, map[string]string{"objectstorage.public-host": "s3.example.test", "objectstorage.rate-limit": "30,60"})
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	middleware, found := middlewareOf(t, c)
	if !found {
		t.Fatal("middleware missing")
	}
	average, _, _ := unstructured.NestedInt64(middleware.Object, "spec", "rateLimit", "average")
	burst, _, _ := unstructured.NestedInt64(middleware.Object, "spec", "rateLimit", "burst")
	if average != 30 || burst != 60 {
		t.Fatalf("middleware %+v", middleware.Object)
	}
}

func TestEndpointReconcilerUsesTheDefaultRateLimit(t *testing.T) {
	c, r := endpointWorld(t, map[string]string{"objectstorage.public-host": "s3.example.test"})
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	middleware, found := middlewareOf(t, c)
	if !found {
		t.Fatal("middleware missing")
	}
	average, _, _ := unstructured.NestedInt64(middleware.Object, "spec", "rateLimit", "average")
	burst, _, _ := unstructured.NestedInt64(middleware.Object, "spec", "rateLimit", "burst")
	if average != 200 || burst != 400 {
		t.Fatalf("middleware %+v", middleware.Object)
	}
}

func TestEndpointReconcilerKeepsTheDefaultRateLimitForAnEmptySetting(t *testing.T) {
	c, r := endpointWorld(t, map[string]string{"objectstorage.public-host": "s3.example.test", "objectstorage.rate-limit": ""})
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	middleware, found := middlewareOf(t, c)
	if !found {
		t.Fatal("middleware missing")
	}
	average, _, _ := unstructured.NestedInt64(middleware.Object, "spec", "rateLimit", "average")
	if average != 200 {
		t.Fatalf("middleware %+v", middleware.Object)
	}
}

func TestEndpointReconcilerRefusesABadRateLimit(t *testing.T) {
	c, r := endpointWorld(t, map[string]string{"objectstorage.public-host": "s3.example.test", "objectstorage.rate-limit": "fast"})
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	if _, found := middlewareOf(t, c); found {
		t.Fatal("middleware made")
	}
}

func TestEndpointReconcilerRemovesTheMiddlewareWhenTheSettingIsOff(t *testing.T) {
	c, r := endpointWorld(t, map[string]string{"objectstorage.public-host": "s3.example.test"})
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	if _, found := middlewareOf(t, c); !found {
		t.Fatal("no middleware before the setting is emptied")
	}
	setting := &platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: "objectstorage.rate-limit"}, Spec: platformv1.SettingSpec{Value: "off"}}
	if err := c.Create(context.Background(), setting); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	if _, found := middlewareOf(t, c); found {
		t.Fatal("the middleware stayed")
	}
	if !endpointExists(t, c, "traefik.io/v1alpha1", "IngressRoute") {
		t.Fatal("the route must stay")
	}
}
