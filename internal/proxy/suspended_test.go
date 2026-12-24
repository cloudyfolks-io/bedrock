package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

// suspendedRights holds a suspended namespace acme-web, allows every access
// and lets only bedrock:root suspend projects.
func suspendedRights(t *testing.T) client.WithWatch {
	t.Helper()
	suspended := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme-web", Labels: map[string]string{commonv1.LabelSuspended: "true"}}}
	return interceptor.NewClient(fakeReader(t, suspended), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			review, isReview := obj.(*authorizationv1.SubjectAccessReview)
			if !isReview {
				return c.Create(ctx, obj, opts...)
			}
			attributes := review.Spec.ResourceAttributes
			review.Status.Allowed = attributes.Verb != iamv1.VerbSuspend || review.Spec.User == "bedrock:root"
			return nil
		},
	})
}

func TestASuspendedProjectTakesOnlyReadsOfSubresources(t *testing.T) {
	onBehalf := "Impersonate-Extra-" + "Iam.cloudyfolks.io%2fon-Behalf-Of"
	const base = "/apis/compute.cloudyfolks.io/v1alpha1/namespaces/acme-web/"
	for _, c := range []struct {
		user, method, path, header string
		want                       int
	}{
		{"bedrock:alice", http.MethodPost, "virtualmachines/vm1/start", "", http.StatusForbidden},
		{"bedrock:alice", http.MethodGet, "virtualmachines/vm1/console/vnc", "", http.StatusForbidden},
		{"bedrock:alice", http.MethodGet, "virtualmachines/vm1/portforward", "", http.StatusForbidden},
		{"bedrock:alice", http.MethodPost, "virtualmachines/vm1/snapshot", "", http.StatusForbidden},
		{"bedrock:alice", http.MethodGet, "containers/web/exec", "", http.StatusForbidden},
		{"bedrock:alice", http.MethodGet, "virtualmachines/vm1/snapshot", "", http.StatusOK},
		{"bedrock:alice", http.MethodGet, "containers/web/logs", "", http.StatusOK},
		{"bedrock:sa:acme-web:runner", http.MethodPost, "virtualmachines/vm1/start", "", http.StatusForbidden},
		{"bedrock:root", http.MethodPost, "virtualmachines/vm1/start", "", http.StatusOK},
		{"bedrock:root", http.MethodPost, "virtualmachines/vm1/start", onBehalf, http.StatusForbidden},
		{"system:serviceaccount:kube-system:robot", http.MethodPost, "virtualmachines/vm1/start", "", http.StatusOK},
	} {
		subs := NewSubresources()
		called := &calledHandler{}
		for _, pair := range [][2]string{
			{"virtualmachines", "start"}, {"virtualmachines", "snapshot"}, {"virtualmachines", "console/vnc"},
			{"virtualmachines", "portforward"}, {"containers", "exec"}, {"containers", "logs"},
		} {
			if err := subs.Register(pair[0], pair[1], called.handler(http.StatusOK)); err != nil {
				t.Fatal(err)
			}
		}
		api := newReviewAPI(t, allowAll)
		api.username = c.user
		rights := suspendedRights(t)
		router := SubresourceRouter(subs, api.upstream(t), rights, rights, http.NotFoundHandler())
		request := httptest.NewRequest(c.method, base+c.path, nil)
		if c.header != "" {
			request.Header.Set("Impersonate-User", c.user)
			request.Header.Set(c.header, "cust-7")
		}
		answer := do(asCaller(router, "caller-token"), request)
		if answer.Code != c.want || c.want == http.StatusForbidden && (!strings.Contains(answer.Body.String(), "project_suspended") || len(called.calls()) != 0) {
			t.Errorf("%s %s %s: %d %s", c.user, c.method, c.path, answer.Code, answer.Body.String())
		}
	}
}

// The answers that open connections share are too old for a new request.
func TestANewSubresourceRequestReadsTheSuspensionAfresh(t *testing.T) {
	subs := NewSubresources()
	if err := subs.Register("virtualmachines", "start", (&calledHandler{}).handler(http.StatusOK)); err != nil {
		t.Fatal(err)
	}
	api := newReviewAPI(t, allowAll)
	api.username = "bedrock:alice"
	rights := suspendedRights(t)
	router := asCaller(SubresourceRouter(subs, api.upstream(t), rights, shareAnswers(rights, time.Hour), http.NotFoundHandler()), "caller-token")
	for _, c := range []struct {
		label string
		want  int
	}{{"null", http.StatusOK}, {`"true"`, http.StatusForbidden}, {"null", http.StatusOK}} {
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme-web"}}
		patch := client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"labels":{"`+commonv1.LabelSuspended+`":`+c.label+`}}}`))
		if err := rights.Patch(context.Background(), namespace, patch); err != nil {
			t.Fatal(err)
		}
		answer := do(router, httptest.NewRequest(http.MethodPost, "/apis/compute.cloudyfolks.io/v1alpha1/namespaces/acme-web/virtualmachines/vm1/start", nil))
		if answer.Code != c.want {
			t.Errorf("label %s: %d %s", c.label, answer.Code, answer.Body.String())
		}
	}
}

func TestAnOpenStreamIntoASuspendedProjectEnds(t *testing.T) {
	rights := suspendedRights(t)
	pods := func(verb, subresource string) authorizationv1.ResourceAttributes {
		return authorizationv1.ResourceAttributes{Namespace: "acme-web", Verb: verb, Resource: "pods", Subresource: subresource, Name: "web"}
	}
	admin := userNamed("root")
	reader := interceptor.NewClient(rights, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, isUser := obj.(*iamv1.User); isUser {
				admin.DeepCopyInto(obj.(*iamv1.User))
				obj.SetName(key.Name)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	for _, c := range []struct {
		name  string
		check openAccess
		want  bool
	}{
		{"exec", accessLeft(reader, "jwt", User{Name: "bedrock:alice"}, pods("get", "exec"), pods("create", "exec")), false},
		{"port forward", accessLeft(reader, "jwt", User{Name: "bedrock:alice"}, pods("create", "portforward")), false},
		{"pod proxy", accessLeft(reader, "jwt", User{Name: "bedrock:alice"}, pods("get", "proxy")), false},
		{"followed log", accessLeft(reader, "jwt", User{Name: "bedrock:alice"}, pods("get", "log")), true},
		{"admin", accessLeft(reader, "jwt", User{Name: "bedrock:root"}, pods("create", "exec")), true},
		{"impersonated", impersonatedAccessLeft(reader, "jwt", User{Name: "bedrock:root"}, rest.ImpersonationConfig{UserName: "bedrock:alice"}, []authorizationv1.ResourceAttributes{pods("create", "exec")}), false},
		{"on behalf", impersonatedAccessLeft(reader, "jwt", User{Name: "bedrock:root"}, rest.ImpersonationConfig{UserName: "bedrock:root", Extra: map[string][]string{"iam.cloudyfolks.io%2fon-behalf-of": {"cust-7"}}}, []authorizationv1.ResourceAttributes{pods("create", "exec")}), false},
	} {
		got, err := c.check(context.Background())
		if err != nil || got != c.want {
			t.Errorf("%s: %t %v", c.name, got, err)
		}
	}
}

func TestAnOpenPortForwardEndsWithTheSuspensionOfItsProject(t *testing.T) {
	startEnv(t)
	privileged := proxyRights(t)
	upstream, err := NewUpstream(testCfg)
	if err != nil {
		t.Fatal(err)
	}
	checkAccessEvery(t, 50*time.Millisecond)
	createIfMissing(t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "forward-web"}})
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "forward-suspended", Namespace: "forward-web"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{"compute.cloudyfolks.io"}, Resources: []string{"virtualmachines/portforward"}, Verbs: []string{"get"}}},
	}
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "forward-suspended", Namespace: "forward-web"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "forward-suspended"},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: "bedrock:alice"}},
	}
	for _, obj := range []client.Object{userNamed("alice"), role, binding} {
		createIfMissing(t, obj)
		t.Cleanup(func() { _ = testClient.Delete(context.Background(), obj) })
	}
	check := accessLeft(privileged, "jwt", User{Name: "bedrock:alice"}, authorizationv1.ResourceAttributes{Namespace: "forward-web", Verb: "get", Group: "compute.cloudyfolks.io", Resource: "virtualmachines", Subresource: "portforward", Name: "vm1"})
	deadline := time.Now().Add(30 * time.Second)
	for allowed := false; !allowed; time.Sleep(100 * time.Millisecond) {
		if allowed, err = check(context.Background()); err != nil || time.Now().After(deadline) {
			t.Fatalf("alice never gets the right: %v", err)
		}
	}
	ended, stop := openForward(t, upstream, privileged, "jwt.shaped.alice")
	defer stop()
	staysOpen(t, ended)
	label := func(value string) {
		t.Helper()
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "forward-web"}}
		patch := client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"labels":{"`+commonv1.LabelSuspended+`":`+value+`}}}`))
		if err := testClient.Patch(context.Background(), namespace, patch); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { label("null") })
	label(`"true"`)
	endsSoon(t, ended)
}
