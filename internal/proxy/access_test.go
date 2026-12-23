package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/secret"
)

const forwardURL = "/apis/compute.cloudyfolks.io/v1alpha1/namespaces/forward-web/virtualmachines/vm1/portforward?port=22"

// proxyRights is a client with the rights of the proxy from its manifest.
func proxyRights(t *testing.T) client.Client {
	t.Helper()
	const account = "system:serviceaccount:bedrock-system:bedrock-proxy"
	createIfMissing(t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "bedrock-system"}})
	raw, err := os.ReadFile(filepath.Join("..", "..", "manifests", "88-proxy", "10-rbac.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	for {
		obj := &unstructured.Unstructured{}
		if err := decoder.Decode(&obj.Object); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		kind, name := obj.GetKind(), obj.GetName()
		if name == "bedrock-proxy-base" || name == "bedrock-proxy" && (kind == "Role" || kind == "RoleBinding") {
			createIfMissing(t, obj)
		}
	}
	createIfMissing(t, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "proxy-rights-under-test"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "bedrock-proxy-base"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "bedrock-proxy", Namespace: "bedrock-system"}},
	})
	as := rest.CopyConfig(testCfg)
	as.Impersonate = rest.ImpersonationConfig{UserName: account, Groups: []string{"system:authenticated"}}
	privileged, err := client.New(as, client.Options{Scheme: testClient.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	return privileged
}

func checkAccessEvery(t *testing.T, every time.Duration) {
	t.Helper()
	previous := accessCheckEvery
	accessCheckEvery = every
	t.Cleanup(func() { accessCheckEvery = previous })
}

// openForward runs a port forward that stays until its context ends.
func openForward(t *testing.T, upstream *Upstream, privileged client.Client, token string) (ended chan struct{}, stop func()) {
	t.Helper()
	subs := NewSubresources()
	entered, ended := make(chan struct{}), make(chan struct{})
	release := make(chan struct{})
	err := subs.Register("virtualmachines", "portforward", func(ctx context.Context, _ client.Client, _ client.ObjectKey, _ http.ResponseWriter, _ *http.Request) {
		close(entered)
		select {
		case <-ctx.Done():
			close(ended)
		case <-release:
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	router := asCaller(SubresourceRouter(subs, upstream, privileged, privileged, http.NotFoundHandler()), token)
	served := make(chan *httptest.ResponseRecorder, 1)
	go func() { served <- do(router, httptest.NewRequest(http.MethodGet, forwardURL, nil)) }()
	select {
	case <-entered:
	case answer := <-served:
		t.Fatalf("the port forward did not open: %d %s", answer.Code, answer.Body.String())
	case <-time.After(30 * time.Second):
		t.Fatal("the port forward did not open")
	}
	var stopped atomic.Bool
	stop = func() {
		if stopped.CompareAndSwap(false, true) {
			close(release)
			<-served
		}
	}
	t.Cleanup(stop)
	return ended, stop
}

func staysOpen(t *testing.T, ended <-chan struct{}) {
	t.Helper()
	select {
	case <-ended:
		t.Fatal("a port forward of a user with the right ended")
	case <-time.After(500 * time.Millisecond):
	}
}

func endsSoon(t *testing.T, ended <-chan struct{}) {
	t.Helper()
	select {
	case <-ended:
	case <-time.After(30 * time.Second):
		t.Fatal("the port forward stays open")
	}
}

func TestAnOpenPortForwardEndsWithTheRightOfItsUser(t *testing.T) {
	startEnv(t)
	privileged := proxyRights(t)
	upstream, err := NewUpstream(testCfg)
	if err != nil {
		t.Fatal(err)
	}
	checkAccessEvery(t, 50*time.Millisecond)
	createIfMissing(t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "forward-web"}})

	alice := &iamv1.User{ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "bedrock-system"}, Spec: iamv1.UserSpec{Username: "alice"}}
	ops := &iamv1.Group{ObjectMeta: metav1.ObjectMeta{Name: "ops", Namespace: "bedrock-system"}, Spec: iamv1.GroupSpec{Members: []string{"alice"}}}
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "forward", Namespace: "forward-web"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{"compute.cloudyfolks.io"}, Resources: []string{"virtualmachines/portforward"}, Verbs: []string{"get"}}},
	}
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "forward", Namespace: "forward-web"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "forward"},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "Group", Name: "bedrock:ops"}},
	}
	for _, obj := range []client.Object{alice, ops, role, binding} {
		createIfMissing(t, obj)
		t.Cleanup(func() { _ = testClient.Delete(context.Background(), obj) })
	}
	update := func(obj client.Object, change func()) {
		t.Helper()
		if err := testClient.Get(context.Background(), client.ObjectKeyFromObject(obj), obj); err != nil {
			t.Fatal(err)
		}
		change()
		if err := testClient.Update(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
	}
	// The authorizer of the API server learns of a binding a moment later.
	open := func() (chan struct{}, func()) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			answer, err := accessLeft(privileged, "jwt", User{Name: "bedrock:alice"}, subresourceAttributes(subresourceTarget{plural: "virtualmachines", subresource: "portforward", key: client.ObjectKey{Namespace: "forward-web", Name: "vm1"}}, http.MethodGet))(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if answer {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("alice never gets the right")
			}
			time.Sleep(100 * time.Millisecond)
		}
		ended, stop := openForward(t, upstream, privileged, "jwt.shaped.alice")
		staysOpen(t, ended)
		return ended, stop
	}

	ended, stop := open()
	update(ops, func() { ops.Spec.Members = nil })
	endsSoon(t, ended)
	stop()
	update(ops, func() { ops.Spec.Members = []string{"alice"} })

	ended, stop = open()
	update(alice, func() { alice.Spec.Disabled = true })
	endsSoon(t, ended)
	stop()
	update(alice, func() { alice.Spec.Disabled = false })

	// The identity provider of the user is gone, which cuts the user off.
	ended, stop = open()
	update(alice, func() { alice.Spec.Source = "gone" })
	endsSoon(t, ended)
	stop()
	update(alice, func() { alice.Spec.Source = "" })

	ended, stop = open()
	if err := testClient.Delete(context.Background(), binding); err != nil {
		t.Fatal(err)
	}
	endsSoon(t, ended)
	stop()
}

// openRights is a client that holds objects and allows every access that is
// asked about.
func openRights(t *testing.T, seen func(authorizationv1.SubjectAccessReviewSpec), objects ...client.Object) client.WithWatch {
	t.Helper()
	return interceptor.NewClient(fakeReader(t, objects...), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			review, isReview := obj.(*authorizationv1.SubjectAccessReview)
			if !isReview {
				return c.Create(ctx, obj, opts...)
			}
			if seen != nil {
				seen(review.Spec)
			}
			review.Status.Allowed = true
			return nil
		},
	})
}

func apiToken(token, user string) *iamv1.APIToken {
	return &iamv1.APIToken{
		ObjectMeta: metav1.ObjectMeta{Name: secret.SHA256Hex(token), Namespace: "bedrock-system"},
		Spec:       iamv1.APITokenSpec{UserRef: user},
	}
}

func userNamed(name string) *iamv1.User {
	return &iamv1.User{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "bedrock-system"}, Spec: iamv1.UserSpec{Username: name}}
}

// The API server answers 401 for a revoked token and also while the webhook of
// authn is away, so a 401 ends nothing and the APIToken decides.
func TestAnOpenPortForwardEndsWithItsAPIToken(t *testing.T) {
	var away atomic.Bool
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case away.Load():
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Unauthorized","code":401}`))
		case strings.HasSuffix(r.URL.Path, "/selfsubjectaccessreviews"):
			_, _ = w.Write([]byte(`{"apiVersion":"authorization.k8s.io/v1","kind":"SelfSubjectAccessReview","status":{"allowed":true}}`))
		default:
			_, _ = w.Write([]byte(`{"apiVersion":"authentication.k8s.io/v1","kind":"SelfSubjectReview","status":{"userInfo":{"username":"bedrock:alice"}}}`))
		}
	})
	checkAccessEvery(t, 20*time.Millisecond)
	token := "brk_" + strings.Repeat("a", 40)
	for name, revoke := range map[string]func(client.Client) error{
		"revoked": func(c client.Client) error { return c.Delete(context.Background(), apiToken(token, "alice")) },
		"expired": func(c client.Client) error {
			stored := apiToken(token, "alice")
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(stored), stored); err != nil {
				return err
			}
			past := metav1.NewTime(time.Now().Add(-time.Minute))
			stored.Spec.ExpiresAt = &past
			return c.Update(context.Background(), stored)
		},
	} {
		t.Run(name, func(t *testing.T) {
			away.Store(false)
			rights := openRights(t, nil, apiToken(token, "alice"), userNamed("alice"))
			ended, _ := openForward(t, api.upstream(t), rights, token)
			away.Store(true)
			staysOpen(t, ended)
			if err := revoke(rights); err != nil {
				t.Fatal(err)
			}
			endsSoon(t, ended)
		})
	}
}

// Connections that ask the same share the reads and the review.
func TestOpenConnectionsShareTheirReviews(t *testing.T) {
	var reviews, reads atomic.Int32
	counted := interceptor.NewClient(openRights(t, func(authorizationv1.SubjectAccessReviewSpec) { reviews.Add(1) }, userNamed("alice")), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			reads.Add(1)
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			reads.Add(1)
			return c.List(ctx, list, opts...)
		},
	})
	const life = 200 * time.Millisecond
	shared := shareAnswers(counted, life)
	check := accessLeft(shared, "jwt", User{Name: "bedrock:alice"}, authorizationv1.ResourceAttributes{Namespace: "web", Verb: "get", Resource: "pods"})
	ask := func() {
		t.Helper()
		var waiting sync.WaitGroup
		for range 50 {
			waiting.Go(func() {
				if allowed, err := check(context.Background()); err != nil || !allowed {
					t.Errorf("check = %v, %v", allowed, err)
				}
			})
		}
		waiting.Wait()
	}
	ask()
	if reads.Load() != 2 || reviews.Load() != 1 {
		t.Fatalf("%d reads and %d reviews, want 2 and 1", reads.Load(), reviews.Load())
	}
	time.Sleep(life)
	ask()
	if reads.Load() != 4 || reviews.Load() != 2 {
		t.Fatalf("after the life of an answer: %d reads and %d reviews, want 4 and 2", reads.Load(), reviews.Load())
	}
}

// A review that fails says nothing about the right, so it ends nothing.
func TestAFailedAccessReviewKeepsTheConnection(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	reviewed := make(chan struct{}, 8)
	ctx, cancel := whileAllowed(context.Background(), time.Millisecond, func(context.Context) (bool, error) {
		select {
		case reviewed <- struct{}{}:
		default:
		}
		return false, errors.New("the API server is away")
	}, []any{"vm", "vm1"})
	for range 3 {
		<-reviewed
	}
	if ctx.Err() != nil {
		t.Fatal("the connection ended")
	}
	cancel()
}

// An open stream of a caller that impersonates ends when the caller may no
// longer do that, or the other user loses the right.
func TestTheAccessOfAnImpersonatingCaller(t *testing.T) {
	startEnv(t)
	privileged := proxyRights(t)
	createIfMissing(t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "impersonate-web"}})
	token := "brk_" + strings.Repeat("c", 40)
	createIfMissing(t, userNamed("carol"), apiToken(token, "carol"))
	actor := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "impersonate-bob"},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"users"}, ResourceNames: []string{"bob"}, Verbs: []string{"impersonate"}},
			{APIGroups: []string{""}, Resources: []string{"serviceaccounts"}, ResourceNames: []string{"runner"}, Verbs: []string{"impersonate"}},
		},
	}
	mayImpersonate := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "impersonate-bob"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "impersonate-bob"},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: "bedrock:carol"}},
	}
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "exec", Namespace: "impersonate-web"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods/exec"}, Verbs: []string{"create"}}},
	}
	mayExec := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "exec", Namespace: "impersonate-web"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "exec"},
		Subjects: []rbacv1.Subject{
			{APIGroup: rbacv1.GroupName, Kind: "User", Name: "bob"},
			{APIGroup: rbacv1.GroupName, Kind: "Group", Name: "system:serviceaccounts:impersonate-web"},
		},
	}
	for _, obj := range []client.Object{actor, mayImpersonate, role, mayExec} {
		createIfMissing(t, obj)
		t.Cleanup(func() { _ = testClient.Delete(context.Background(), obj) })
	}
	exec := []authorizationv1.ResourceAttributes{{Namespace: "impersonate-web", Verb: "create", Version: "v1", Resource: "pods", Subresource: "exec", Name: "p1"}}
	for name, caller := range map[string]struct{ token, target string }{
		"a sign-in":                 {"jwt", "bob"},
		"an API token":              {token, "bob"},
		"as a service account":      {"jwt", "system:serviceaccount:impersonate-web:runner"},
		"a token and such a target": {token, "system:serviceaccount:impersonate-web:runner"},
	} {
		t.Run(name, func(t *testing.T) {
			check := impersonatedAccessLeft(privileged, caller.token, User{Name: "bedrock:carol"}, rest.ImpersonationConfig{UserName: caller.target}, exec)
			becomes := func(want bool) {
				t.Helper()
				deadline := time.Now().Add(30 * time.Second)
				for {
					got, err := check(context.Background())
					if err != nil {
						t.Fatal(err)
					}
					if got == want {
						return
					}
					if time.Now().After(deadline) {
						t.Fatalf("access = %v, want %v", got, want)
					}
					time.Sleep(100 * time.Millisecond)
				}
			}
			becomes(true)
			for _, binding := range []client.Object{mayImpersonate, mayExec} {
				if err := testClient.Delete(context.Background(), binding); err != nil {
					t.Fatal(err)
				}
				becomes(false)
				binding.SetResourceVersion("")
				createIfMissing(t, binding)
				becomes(true)
			}
		})
	}
}
