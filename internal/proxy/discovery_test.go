package proxy

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"slices"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
)

const (
	acceptGroupList  = "application/json"
	acceptAggregated = "application/json;g=apidiscovery.k8s.io;v=v2;as=APIGroupDiscoveryList"
)

// groupOf resolves a name as kubectl does it.
func groupOf(t *testing.T, server string) (func(name string) string, []*metav1.APIResourceList) {
	t.Helper()
	dc, err := discovery.NewDiscoveryClientForConfig(&rest.Config{Host: server})
	if err != nil {
		t.Fatal(err)
	}
	groups, err := restmapper.GetAPIGroupResources(dc)
	if err != nil {
		t.Fatal(err)
	}
	_, lists, err := dc.ServerGroupsAndResources()
	if err != nil {
		t.Fatal(err)
	}
	mapper := restmapper.NewShortcutExpander(restmapper.NewDiscoveryRESTMapper(groups), dc, nil)
	return func(name string) string {
		found, err := mapper.ResourceFor(schema.GroupVersionResource{Resource: name})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return found.Group
	}, lists
}

func TestKubectlFindsTheKindsOfBedrockByTheirShortNames(t *testing.T) {
	startEnv(t)
	u, err := NewUpstream(testCfg)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(asCaller(APIPassThrough(u), "token-admin"))
	t.Cleanup(server.Close)
	group, lists := groupOf(t, server.URL)
	names := 0
	for _, list := range lists {
		gv, err := schema.ParseGroupVersion(list.GroupVersion)
		if err != nil {
			t.Fatal(err)
		}
		if !bedrockapi.Serves(gv.Group) {
			continue
		}
		for _, resource := range list.APIResources {
			if strings.Contains(resource.Name, "/") {
				continue
			}
			for _, name := range append([]string{resource.Name, resource.SingularName}, resource.ShortNames...) {
				// kubectl keeps these for the kinds of Kubernetes, and prole and bsa for those of Bedrock.
				if slices.Contains([]string{"role", "roles", "serviceaccount", "serviceaccounts"}, name) {
					continue
				}
				names++
				if got := group(name); got != gv.Group {
					t.Errorf("%s is of %s, want %s", name, got, gv.Group)
				}
			}
		}
	}
	if names < 100 {
		t.Fatalf("checked %d names only", names)
	}
}

// kubectl keeps the list on disk for as long as the server confirms its ETag,
// so a list from before the sorting must not be confirmed.
func TestDiscoveryConfirmsNoCachedList(t *testing.T) {
	startEnv(t)
	u, err := NewUpstream(testCfg)
	if err != nil {
		t.Fatal(err)
	}
	ask := func(handler http.Handler, etag string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/apis", nil)
		req.Header.Set("Accept", acceptAggregated)
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		return do(asCaller(handler, "token-admin"), req)
	}
	unsorted := &httputil.ReverseProxy{Transport: u.transport, Rewrite: rewriteRequest(u, stripUntrustedHeaders)}
	etag := ask(unsorted, "").Header().Get("ETag")
	if rec := ask(unsorted, etag); etag == "" || rec.Code != http.StatusNotModified {
		t.Fatalf("the API server does not confirm its ETag %q: %d", etag, rec.Code)
	}
	rec := ask(APIPassThrough(u), etag)
	if rec.Code != http.StatusOK || rec.Header().Get("ETag") != "" {
		t.Fatalf("%d, ETag %q", rec.Code, rec.Header().Get("ETag"))
	}
	if names := groupNames(t, rec.Body.Bytes(), "items"); !bedrockapi.Serves(names[1]) {
		t.Fatalf("groups %v", names[:2])
	}
}

func TestTheGroupsOfBedrockHideNoBuiltInKind(t *testing.T) {
	c := startEnv(t)
	scheme := runtime.NewScheme()
	if err := apiextensionsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	reader, err := client.New(testCfg, client.Options{Scheme: scheme, Mapper: c.RESTMapper()})
	if err != nil {
		t.Fatal(err)
	}
	var crds apiextensionsv1.CustomResourceDefinitionList
	if err := reader.List(context.Background(), &crds); err != nil {
		t.Fatal(err)
	}
	custom := map[string]bool{}
	for _, crd := range crds.Items {
		custom[crd.Spec.Group] = true
	}
	u, err := NewUpstream(testCfg)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(asCaller(APIPassThrough(u), "token-admin"))
	t.Cleanup(server.Close)
	group, lists := groupOf(t, server.URL)
	names := 0
	for _, list := range lists {
		gv, err := schema.ParseGroupVersion(list.GroupVersion)
		if err != nil {
			t.Fatal(err)
		}
		if custom[gv.Group] {
			continue
		}
		for _, resource := range list.APIResources {
			if strings.Contains(resource.Name, "/") {
				continue
			}
			for _, name := range append([]string{resource.Name, resource.SingularName}, resource.ShortNames...) {
				names++
				if got := group(name); bedrockapi.Serves(got) {
					t.Errorf("%s of %q is hidden by %s", name, gv.Group, got)
				}
			}
		}
	}
	if names < 100 {
		t.Fatalf("checked %d names only", names)
	}
}

func groupNames(t *testing.T, body []byte, list string) []string {
	t.Helper()
	var answer map[string]json.RawMessage
	if err := json.Unmarshal(body, &answer); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	var groups []struct {
		Name     string `json:"name"`
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(answer[list], &groups); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	names := make([]string, 0, len(groups))
	for _, group := range groups {
		names = append(names, group.Name+group.Metadata.Name)
	}
	return names
}

func TestDiscoveryListsTheGroupsOfBedrockFirst(t *testing.T) {
	want := []string{"rbac.authorization.k8s.io", "network.cloudyfolks.io", "storage.cloudyfolks.io", "apps", "fabric.cloudyfolks.io"}
	for name, test := range map[string]struct{ accept, list, body string }{
		"group list": {acceptGroupList, "groups", `{"kind":"APIGroupList","apiVersion":"v1","groups":[{"name":"apps"},{"name":"rbac.authorization.k8s.io"},{"name":"fabric.cloudyfolks.io"},{"name":"network.cloudyfolks.io","versions":[{"groupVersion":"network.cloudyfolks.io/v1alpha1"}]},{"name":"storage.cloudyfolks.io"}]}`},
		"aggregated": {acceptAggregated, "items", `{"kind":"APIGroupDiscoveryList","apiVersion":"apidiscovery.k8s.io/v2","metadata":{},"items":[{"metadata":{"name":"apps"}},{"metadata":{"name":"rbac.authorization.k8s.io"}},{"metadata":{"name":"fabric.cloudyfolks.io"}},{"metadata":{"name":"network.cloudyfolks.io"},"versions":[{"version":"v1alpha1"}]},{"metadata":{"name":"storage.cloudyfolks.io"}}]}`},
	} {
		t.Run(name, func(t *testing.T) {
			api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", test.accept)
				if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
					_, _ = io.WriteString(w, test.body)
					return
				}
				w.Header().Set("Content-Encoding", "gzip")
				zipped := gzip.NewWriter(w)
				_, _ = io.WriteString(zipped, test.body)
				_ = zipped.Close()
			})
			for _, encoding := range []string{"", "gzip"} {
				req := httptest.NewRequest(http.MethodGet, "/apis?timeout=32s", nil)
				req.Header.Set("Accept", test.accept)
				if encoding != "" {
					req.Header.Set("Accept-Encoding", encoding)
				}
				rec := do(asCaller(APIPassThrough(api.upstream(t)), "t"), req)
				if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != test.accept {
					t.Fatalf("%d %v", rec.Code, rec.Header())
				}
				if got := groupNames(t, rec.Body.Bytes(), test.list); !slices.Equal(got, want) {
					t.Fatalf("encoding %q: %v", encoding, got)
				}
				if !strings.Contains(rec.Body.String(), `"versions":[{"`) || !strings.Contains(rec.Body.String(), `"kind":"APIGroup`) {
					t.Fatalf("lost fields: %s", rec.Body.String())
				}
			}
		})
	}
}

func TestDiscoveryKeepsTheLengthOfAHeadAnswer(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", acceptGroupList)
		w.Header().Set("Content-Length", "1234")
	})
	rec := do(asCaller(APIPassThrough(api.upstream(t)), "t"), httptest.NewRequest(http.MethodHead, "/apis", nil))
	if got := rec.Header().Get("Content-Length"); got != "1234" {
		t.Fatalf("Content-Length %q", got)
	}
}

func TestDiscoveryLeavesOtherAnswersAlone(t *testing.T) {
	list := `{"groups": [{"name":"apps"}, {"name":"network.cloudyfolks.io"}]}`
	for name, test := range map[string]struct {
		path, contentType, body string
		status                  int
	}{
		"one group": {"/apis/apps", "application/json", list, http.StatusOK},
		"refused":   {"/apis", "application/json", `{"kind": "Status","code": 403}`, http.StatusForbidden},
		"protobuf":  {"/apis", "application/vnd.kubernetes.protobuf", "k8s\x00\x01", http.StatusOK},
		"no groups": {"/apis", "application/json", `{"ok": true}`, http.StatusOK},
		"broken":    {"/apis", "application/json", `{"groups": [`, http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			api := newFakeAPI(t, func(w http.ResponseWriter, _ *http.Request) {
				if test.contentType != "" {
					w.Header().Set("Content-Type", test.contentType)
				}
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.body)
			})
			rec := do(asCaller(APIPassThrough(api.upstream(t)), "t"), httptest.NewRequest(http.MethodGet, test.path, nil))
			if rec.Code != test.status || rec.Body.String() != test.body {
				t.Fatalf("%d %q", rec.Code, rec.Body.String())
			}
		})
	}
}
