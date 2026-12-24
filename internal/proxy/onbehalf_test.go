package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	auditv1 "k8s.io/apiserver/pkg/apis/audit/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

const behalfNamespace = "behalf-web"

const onBehalfHeader = "Impersonate-Extra-Iam.cloudyfolks.io%2fon-Behalf-Of"

// auditEvent waits for an event of the audit log that match accepts.
func auditEvent(t *testing.T, match func(auditv1.Event) bool) auditv1.Event {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for ; ; time.Sleep(200 * time.Millisecond) {
		raw, err := os.ReadFile(auditLog)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(raw), "\n") {
			var event auditv1.Event
			if json.Unmarshal([]byte(line), &event) == nil && event.ObjectRef != nil && match(event) {
				return event
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("no such event in the audit log")
		}
	}
}

// onceName keeps what one run writes, and its audit events, apart from those
// of an earlier run of -count.
func onceName(name string) string {
	return name + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
}

func impersonateRule(group, resource string, names ...string) rbacv1.PolicyRule {
	return rbacv1.PolicyRule{APIGroups: []string{group}, Resources: []string{resource}, ResourceNames: names, Verbs: []string{"impersonate"}}
}

// behalfRights lets alice stop the VMs of behalf-web, create ConfigMaps
// there, and impersonate herself and bob for a customer. Bob may do nothing.
// Dave has the same access and only the constrained impersonation of
// Kubernetes, for the reviews.
func behalfRights(t *testing.T) {
	t.Helper()
	startEnv(t)
	createIfMissing(t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: behalfNamespace}})
	alice := rbacv1.Subject{APIGroup: rbacv1.GroupName, Kind: "User", Name: "bedrock:alice"}
	dave := rbacv1.Subject{APIGroup: rbacv1.GroupName, Kind: "User", Name: "bedrock:dave"}
	grant := func(name string, subjects []rbacv1.Subject, rules ...rbacv1.PolicyRule) {
		createIfMissing(t,
			&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: rules},
			&rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name},
				Subjects:   subjects,
			})
	}
	grant("behalf-access", []rbacv1.Subject{alice, dave},
		rbacv1.PolicyRule{APIGroups: []string{"compute.cloudyfolks.io"}, Resources: []string{"virtualmachines/stop"}, Verbs: []string{"update"}},
		rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"create"}})
	grant("behalf-impersonate", []rbacv1.Subject{alice},
		impersonateRule("", "users", "bedrock:alice", "bedrock:bob"),
		impersonateRule("", "groups", "bedrock:ops"),
		impersonateRule("authentication.k8s.io", "userextras/"+iamv1.ExtraOnBehalfOf))
	grant("behalf-constrained", []rbacv1.Subject{dave},
		impersonateRule("authentication.k8s.io", "users", "bedrock:alice"),
		rbacv1.PolicyRule{APIGroups: []string{"authentication.k8s.io"}, Resources: []string{"users"}, Verbs: []string{"impersonate:user-info"}},
		rbacv1.PolicyRule{APIGroups: []string{"authorization.k8s.io"}, Resources: []string{"selfsubjectaccessreviews"}, Verbs: []string{"impersonate-on:user-info:create"}},
		rbacv1.PolicyRule{APIGroups: []string{"authentication.k8s.io"}, Resources: []string{"selfsubjectreviews"}, Verbs: []string{"impersonate-on:user-info:create"}})
	waitForAccess(t, "token-dave", authorizationv1.ResourceAttributes{Verb: "impersonate:user-info", Group: "authentication.k8s.io", Resource: "users", Name: "bedrock:alice"})
	waitForAccess(t, jwtShapedAlice, authorizationv1.ResourceAttributes{Verb: "impersonate", Group: "authentication.k8s.io", Resource: "userextras", Subresource: iamv1.ExtraOnBehalfOf})
	waitForAccess(t, jwtShapedAlice, authorizationv1.ResourceAttributes{Namespace: behalfNamespace, Verb: "update", Group: "compute.cloudyfolks.io", Resource: "virtualmachines", Subresource: "stop"})
}

// behalfRouter serves the stop of a VM of behalf-web, which writes a
// ConfigMap with the rights of the proxy.
func behalfRouter(t *testing.T) http.Handler {
	t.Helper()
	upstream, err := NewUpstream(testCfg)
	if err != nil {
		t.Fatal(err)
	}
	privileged, err := client.New(AttributedConfig(testCfg), client.Options{Scheme: testClient.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	subs := NewSubresources()
	err = subs.Register("virtualmachines", "stop", func(ctx context.Context, c client.Client, key client.ObjectKey, w http.ResponseWriter, _ *http.Request) {
		if err := c.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusAccepted)
	})
	if err != nil {
		t.Fatal(err)
	}
	return SubresourceRouter(subs, upstream, privileged, privileged, APIPassThrough(upstream))
}

func asSelf(user string, customer ...string) http.Header {
	header := http.Header{"Impersonate-User": {user}, "Impersonate-Group": {"bedrock:ops"}}
	if len(customer) > 0 {
		header[onBehalfHeader] = customer
	}
	return header
}

func stopVM(router http.Handler, token, name string, header http.Header) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/apis/compute.cloudyfolks.io/v1alpha1/namespaces/"+behalfNamespace+"/virtualmachines/"+name+"/stop", nil)
	for key, values := range header {
		request.Header[key] = values
	}
	return do(asCaller(router, token), request)
}

func proxyWrote(name string) func(auditv1.Event) bool {
	return func(e auditv1.Event) bool {
		return e.Verb == "create" && e.ObjectRef.Resource == "configmaps" && e.ObjectRef.Namespace == behalfNamespace && e.ObjectRef.Name == name && e.Stage == auditv1.StageResponseComplete
	}
}

func TestTheAuditLogNamesTheActorAndTheCustomerOfASubresource(t *testing.T) {
	behalfRights(t)
	router := behalfRouter(t)
	for _, c := range []struct {
		name   string
		header http.Header
		agent  string
	}{
		{"own", nil, "bedrock-proxy actor=bedrock:alice"},
		{"for-customer", asSelf("bedrock:alice", "cust-7"), "bedrock-proxy actor=bedrock:alice on-behalf-of=cust-7"},
		{"escaped", asSelf("bedrock:alice", "cust 7 actor=root/;,é"), "bedrock-proxy actor=bedrock:alice on-behalf-of=cust%207%20actor=root%2F%3B%2C%C3%A9"},
	} {
		name := onceName(c.name)
		if answer := stopVM(router, jwtShapedAlice, name, c.header); answer.Code != http.StatusAccepted {
			t.Fatalf("%s: %d %s", c.name, answer.Code, answer.Body.String())
		}
		if event := auditEvent(t, proxyWrote(name)); event.UserAgent != c.agent {
			t.Errorf("%s: user agent %q, want %q", c.name, event.UserAgent, c.agent)
		}
	}
}

func TestASubresourceTakesOnlyAnImpersonationThatTheCallerMayUse(t *testing.T) {
	behalfRights(t)
	router := behalfRouter(t)
	for _, c := range []struct {
		name, token string
		header      http.Header
		want        int
		code        string
	}{
		{"no-right", "token-bob", asSelf("bedrock:bob", "cust-7"), http.StatusForbidden, "forbidden"},
		{"other-group", jwtShapedAlice, http.Header{"Impersonate-User": {"bedrock:alice"}, "Impersonate-Group": {"system:masters"}}, http.StatusForbidden, "forbidden"},
		{"other-extra", jwtShapedAlice, http.Header{"Impersonate-User": {"bedrock:alice"}, "Impersonate-Extra-Scopes": {"all"}}, http.StatusForbidden, "forbidden"},
		{"rights-of-the-other", jwtShapedAlice, asSelf("bedrock:bob"), http.StatusForbidden, "forbidden"},
		{"constrained-only", "token-dave", http.Header{"Impersonate-User": {"bedrock:alice"}}, http.StatusForbidden, "forbidden"},
		{"no-user", jwtShapedAlice, http.Header{onBehalfHeader: {"cust-7"}}, http.StatusBadRequest, "invalid_request"},
		{"too-long", jwtShapedAlice, asSelf("bedrock:alice", strings.Repeat("a", 129)), http.StatusBadRequest, "invalid_on_behalf_of"},
		{"empty", jwtShapedAlice, asSelf("bedrock:alice", ""), http.StatusBadRequest, "invalid_on_behalf_of"},
		{"two", jwtShapedAlice, asSelf("bedrock:alice", "cust-7", "cust-8"), http.StatusBadRequest, "invalid_on_behalf_of"},
	} {
		name := onceName(c.name)
		answer := stopVM(router, c.token, name, c.header)
		if answer.Code != c.want || !strings.Contains(answer.Body.String(), `"`+c.code+`"`) {
			t.Errorf("%s: %d %s", c.name, answer.Code, answer.Body.String())
		}
		var written corev1.ConfigMap
		if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: behalfNamespace, Name: name}, &written); err == nil {
			t.Errorf("%s: the handler ran", c.name)
		}
	}
	if answer := stopVM(router, jwtShapedAlice, onceName("longest"), asSelf("bedrock:alice", strings.Repeat("a", 128))); answer.Code != http.StatusAccepted {
		t.Errorf("a value of 128 bytes: %d %s", answer.Code, answer.Body.String())
	}
}

func TestAnObjectCreatedForACustomerNamesItInTheAuditLog(t *testing.T) {
	behalfRights(t)
	router := behalfRouter(t)
	path := "/api/v1/namespaces/" + behalfNamespace + "/configmaps"
	direct := onceName("direct")
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"`+direct+`"}}`))
	request.Header = asSelf("bedrock:alice", "cust-7")
	request.Header.Set("Content-Type", "application/json")
	if answer := do(asCaller(router, jwtShapedAlice), request); answer.Code != http.StatusCreated {
		t.Fatalf("%d %s", answer.Code, answer.Body.String())
	}
	event := auditEvent(t, proxyWrote(direct))
	if event.User.Username != "bedrock:alice" || event.ImpersonatedUser == nil || event.ImpersonatedUser.Username != "bedrock:alice" {
		t.Fatalf("user %+v impersonated %+v", event.User, event.ImpersonatedUser)
	}
	if got := event.ImpersonatedUser.Extra[iamv1.ExtraOnBehalfOf]; len(got) != 1 || got[0] != "cust-7" {
		t.Errorf("extra of the impersonated user: %+v", event.ImpersonatedUser.Extra)
	}

	long := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
	long.Header = asSelf("bedrock:alice", strings.Repeat("a", 129))
	if answer := do(asCaller(router, jwtShapedAlice), long); answer.Code != http.StatusBadRequest {
		t.Errorf("a long value in the pass-through: %d %s", answer.Code, answer.Body.String())
	}
}

func TestTheRequestLogNamesTheCustomerOfARefusedSubresource(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	for _, c := range []struct {
		name  string
		allow func(authorizationv1.ResourceAttributes) bool
	}{
		{"no right to impersonate", func(authorizationv1.ResourceAttributes) bool { return false }},
		{"no access", func(a authorizationv1.ResourceAttributes) bool { return a.Verb == "impersonate" }},
	} {
		logs.Reset()
		_, _, _, _, router, _ := routerFixture(t, c.allow)
		request := httptest.NewRequest(http.MethodPost, vmStart, nil)
		request.Header = asSelf("bedrock:alice", "cust 7")
		if answer := do(requestLog(asCaller(router, "caller-token")), request); answer.Code != http.StatusForbidden {
			t.Fatalf("%s: %d %s", c.name, answer.Code, answer.Body.String())
		}
		if want := "user=bedrock:alice onBehalfOf=cust%207\n"; !strings.Contains(logs.String(), want) {
			t.Errorf("%s: the log lacks %q: %q", c.name, want, logs.String())
		}
	}
}

// agentOfAHandler is the User-Agent of what a handler does with the rights of
// the proxy for a request of caller.
func agentOfAHandler(t *testing.T, review http.HandlerFunc, caller Caller, header http.Header) string {
	t.Helper()
	reviews := newFakeAPI(t, review)
	cluster := newFakeAPI(t, answerOK)
	privileged, err := rest.HTTPClientFor(AttributedConfig(cluster.restConfig()))
	if err != nil {
		t.Fatal(err)
	}
	subs := NewSubresources()
	err = subs.Register("virtualmachines", "start", func(ctx context.Context, _ client.Client, _ client.ObjectKey, w http.ResponseWriter, _ *http.Request) {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, cluster.server.URL, nil)
		if err != nil {
			t.Error(err)
			return
		}
		response, err := privileged.Do(request)
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	})
	if err != nil {
		t.Fatal(err)
	}
	router := SubresourceRouter(subs, reviews.upstream(t), fakeReader(t), fakeReader(t), http.NotFoundHandler())
	request := httptest.NewRequest(http.MethodPost, vmStart, nil)
	request.Header = header
	do(router, request.WithContext(WithCaller(request.Context(), caller)))
	seen := cluster.seen()
	if len(seen) != 1 {
		t.Fatalf("the handler sent %d requests", len(seen))
	}
	return seen[0].Header.Get("User-Agent")
}

// tokenReviews answers for an API token of alice. An impersonated user has none
// of the extras of the token.
func tokenReviews(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if strings.HasSuffix(r.URL.Path, "/selfsubjectaccessreviews") {
		_, _ = io.WriteString(w, `{"apiVersion":"authorization.k8s.io/v1","kind":"SelfSubjectAccessReview","status":{"allowed":true}}`)
		return
	}
	extra := `,"extra":{"` + iamv1.ExtraAPIToken + `":["hash-1"],"` + iamv1.ExtraTokenUser + `":["bedrock:alice"]}`
	if r.Header.Get("Impersonate-User") != "" {
		extra = ""
	}
	_, _ = io.WriteString(w, `{"apiVersion":"authentication.k8s.io/v1","kind":"SelfSubjectReview","status":{"userInfo":{"username":"bedrock:token:uid-1"`+extra+`}}}`)
}

func TestAnAPITokenThatImpersonatesItselfStaysInTheRecord(t *testing.T) {
	got := agentOfAHandler(t, tokenReviews, Caller{Token: "brk_token"}, asSelf("bedrock:token:uid-1", "cust-7"))
	want := "bedrock-proxy actor=bedrock:token:uid-1 on-behalf-of=cust-7 api-token=hash-1 token-user=bedrock:alice"
	if got != want {
		t.Errorf("user agent %q, want %q", got, want)
	}
}

func TestAConsoleSessionCannotImpersonate(t *testing.T) {
	cookie := Caller{Token: jwtShapedAlice, Principal: &Principal{Subject: "alice"}}
	got := agentOfAHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Impersonate-User") != "" || r.Header.Get(onBehalfHeader) != "" {
			t.Errorf("the review impersonates: %v", r.Header)
		}
		tokenReviews(w, r)
	}, cookie, asSelf("bedrock:root", "cust-7"))
	if want := "bedrock-proxy actor=bedrock:alice"; got != want {
		t.Errorf("user agent %q, want %q", got, want)
	}
}

func TestAnOpenStreamEndsWithTheRightToNameItsCustomer(t *testing.T) {
	rights := interceptor.NewClient(fakeReader(t), interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			review := obj.(*authorizationv1.SubjectAccessReview)
			review.Status.Allowed = review.Spec.ResourceAttributes.Resource != "userextras"
			return nil
		},
	})
	as := rest.ImpersonationConfig{UserName: "system:serviceaccount:web:robot", Extra: map[string][]string{"iam.cloudyfolks.io%2fon-behalf-of": {"cust-7"}}}
	check := impersonatedAccessLeft(rights, "jwt", User{Name: "admin"}, as, nil)
	if allowed, err := check(context.Background()); err != nil || allowed {
		t.Errorf("allowed %t %v", allowed, err)
	}
}

func TestTheServedProxyNamesTheActorInWhatItWrites(t *testing.T) {
	behalfRights(t)
	fx := newServerFixture(t, "lab.example")
	served := onceName("served")
	err := fx.subs.Register("virtualmachines", "start", func(ctx context.Context, c client.Client, _ client.ObjectKey, w http.ResponseWriter, _ *http.Request) {
		if err := c.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: behalfNamespace, Name: served}}); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusAccepted)
	})
	if err != nil {
		t.Fatal(err)
	}
	answer := fx.call(t, http.MethodPost, "api.lab.example", vmStart, http.Header{"Authorization": {"Bearer " + jwtShapedAlice}}, nil)
	if answer.StatusCode != http.StatusAccepted {
		t.Fatalf("%d %s", answer.StatusCode, bodyOf(t, answer))
	}
	if event := auditEvent(t, proxyWrote(served)); event.UserAgent != "bedrock-proxy actor=bedrock:alice" {
		t.Errorf("user agent %q", event.UserAgent)
	}
}
