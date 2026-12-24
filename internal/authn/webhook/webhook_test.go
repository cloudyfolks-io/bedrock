package webhook

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/policy"
	"github.com/cloudyfolks-io/bedrock/internal/authn/secret"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/tenancy"
	"github.com/cloudyfolks-io/bedrock/internal/testenv"
)

func TestMain(m *testing.M) { testenv.Main(m) }

const testBearer = "webhook-bearer-0123456789abcdefghij"

func TestReview(t *testing.T) {
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	alice := iamv1.User{ObjectMeta: metav1.ObjectMeta{Name: "alice", UID: "uid-alice"}, Spec: iamv1.UserSpec{Username: "alice"}}
	disabled := *alice.DeepCopy()
	disabled.Spec.Disabled = true
	tokenFor := func(user string, expiresAt *metav1.Time) iamv1.APIToken {
		return iamv1.APIToken{ObjectMeta: metav1.ObjectMeta{Name: "hash"}, Spec: iamv1.APITokenSpec{UserRef: user, ExpiresAt: expiresAt}}
	}
	future := metav1.NewTime(now.Add(time.Hour))
	exact := metav1.NewTime(now)
	past := metav1.NewTime(now.Add(-time.Second))
	valid := authenticationv1.TokenReviewStatus{
		Authenticated: true,
		User: authenticationv1.UserInfo{
			Username: "bedrock:alice",
			UID:      "uid-alice",
			Groups:   []string{"bedrock:bedrock-admins", "bedrock:ops"},
			Extra:    map[string]authenticationv1.ExtraValue{iamv1.ExtraAPIToken: {"hash"}, iamv1.ExtraTokenUser: {"bedrock:alice"}},
		},
	}
	cases := []struct {
		name  string
		token iamv1.APIToken
		user  iamv1.User
		want  authenticationv1.TokenReviewStatus
	}{
		{"no expiry", tokenFor("alice", nil), alice, valid},
		{"future expiry", tokenFor("alice", &future), alice, valid},
		{"expires now", tokenFor("alice", &exact), alice, authenticationv1.TokenReviewStatus{}},
		{"expired", tokenFor("alice", &past), alice, authenticationv1.TokenReviewStatus{}},
		{"disabled", tokenFor("alice", nil), disabled, authenticationv1.TokenReviewStatus{}},
		{"wrong user", tokenFor("bob", nil), alice, authenticationv1.TokenReviewStatus{}},
		{"empty user", tokenFor("", nil), iamv1.User{}, authenticationv1.TokenReviewStatus{}},
	}
	for _, tc := range cases {
		identity, ok := policy.TokenUser(tc.token, tc.user, []string{"ops", "bedrock-admins"}, now)
		got := authenticationv1.TokenReviewStatus{Authenticated: ok, User: identity}
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestTouchDue(t *testing.T) {
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	at := func(ago time.Duration) *metav1.Time {
		value := metav1.NewTime(now.Add(-ago))
		return &value
	}
	cases := []struct {
		lastUsed *metav1.Time
		want     bool
	}{
		{nil, true},
		{at(0), false},
		{at(59 * time.Second), false},
		{at(time.Minute), true},
		{at(2 * time.Minute), true},
	}
	for _, tc := range cases {
		if got := TouchDue(tc.lastUsed, now); got != tc.want {
			t.Fatalf("TouchDue(%v) = %v, want %v", tc.lastUsed, got, tc.want)
		}
	}
}

type countingReader struct {
	client.Reader
	mu    sync.Mutex
	reads int
}

func (r *countingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	r.mu.Lock()
	r.reads++
	r.mu.Unlock()
	return r.Reader.Get(ctx, key, obj, opts...)
}

func (r *countingReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	r.mu.Lock()
	r.reads++
	r.mu.Unlock()
	return r.Reader.List(ctx, list, opts...)
}

func (r *countingReader) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reads
}

func startTestEnv(t *testing.T) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := bedrockapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cfg := testenv.Start(t, testenv.Options{CRDPaths: testenv.CRDPaths()[:1]})
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}}); err != nil {
		t.Fatal(err)
	}
	return c
}

func seed(t *testing.T, c client.Client) (iamv1.User, string) {
	t.Helper()
	ctx := context.Background()
	alice := &iamv1.User{
		ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: release.SystemNamespace},
		Spec:       iamv1.UserSpec{Username: "alice", Methods: []string{iamv1.MethodPassword}},
	}
	ops := &iamv1.Group{
		ObjectMeta: metav1.ObjectMeta{Name: "ops", Namespace: release.SystemNamespace},
		Spec:       iamv1.GroupSpec{Members: []string{"alice"}},
	}
	token, err := secret.NewAPIToken(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	stored := &iamv1.APIToken{
		ObjectMeta: metav1.ObjectMeta{Name: secret.SHA256Hex(token), Namespace: release.SystemNamespace},
		Spec:       iamv1.APITokenSpec{UserRef: "alice", Description: "ci"},
	}
	for _, obj := range []client.Object{alice, ops, stored} {
		if err := c.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	return *alice, token
}

func serve(t *testing.T, reader client.Reader, writer client.Client, clock func() time.Time, bearers func(context.Context) ([]string, error)) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(Handler(reader, writer, clock, bearers))
	t.Cleanup(server.Close)
	return server
}

func fixedBearer(context.Context) ([]string, error) {
	return []string{testBearer}, nil
}

func review(t *testing.T, server *httptest.Server, authorization, token string) (int, authenticationv1.TokenReview) {
	t.Helper()
	body, err := json.Marshal(authenticationv1.TokenReview{
		TypeMeta: metav1.TypeMeta{APIVersion: "authentication.k8s.io/v1", Kind: "TokenReview"},
		Spec:     authenticationv1.TokenReviewSpec{Token: token},
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, server.URL+"/webhook/v1/tokenreview", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var answer authenticationv1.TokenReview
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
			t.Fatal(err)
		}
	}
	return resp.StatusCode, answer
}

func TestWebhookNeedsBearer(t *testing.T) {
	c := startTestEnv(t)
	_, token := seed(t, c)
	server := serve(t, c, c, time.Now, fixedBearer)
	for _, authorization := range []string{"", "Bearer wrong", "Bearer ", "Basic " + testBearer, testBearer} {
		if status, _ := review(t, server, authorization, token); status != http.StatusUnauthorized {
			t.Fatalf("authorization %q: status %d, want 401", authorization, status)
		}
	}
	status, answer := review(t, server, "Bearer "+testBearer, token)
	if status != http.StatusOK || !answer.Status.Authenticated || answer.APIVersion != "authentication.k8s.io/v1" || answer.Kind != "TokenReview" {
		t.Fatalf("status %d, answer %+v", status, answer)
	}
	broken := serve(t, c, c, time.Now, func(context.Context) ([]string, error) {
		return nil, errors.New("secret bedrock-authn-webhook-token not found")
	})
	if status, _ := review(t, broken, "Bearer "+testBearer, token); status != http.StatusServiceUnavailable {
		t.Fatalf("unreadable bearer: status %d, want 503", status)
	}
	get, err := server.Client().Get(server.URL + "/webhook/v1/tokenreview")
	if err != nil {
		t.Fatal(err)
	}
	get.Body.Close()
	if get.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET: status %d", get.StatusCode)
	}
}

func TestWebhookIgnoresOtherTokens(t *testing.T) {
	c := startTestEnv(t)
	seed(t, c)
	reader := &countingReader{Reader: c}
	server := serve(t, reader, c, time.Now, fixedBearer)
	for _, token := range []string{"", "eyJhbGciOiJFUzI1NiJ9.eyJzdWIiOiJhbGljZSJ9.c2ln", "brk_short", "brk_0123456789abcdefghijABCDEFGHIJ012345678!", "BRK_0123456789abcdefghijABCDEFGHIJ0123456789"} {
		status, answer := review(t, server, "Bearer "+testBearer, token)
		if status != http.StatusOK || answer.Status.Authenticated || answer.Status.Error != "" {
			t.Fatalf("token %q: status %d, answer %+v", token, status, answer.Status)
		}
	}
	if reads := reader.count(); reads != 0 {
		t.Fatalf("a non-brk_ token must not reach the API, %d reads", reads)
	}
	unknown, err := secret.NewAPIToken(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, answer := review(t, server, "Bearer "+testBearer, unknown); answer.Status.Authenticated {
		t.Fatalf("an unknown token must fail: %+v", answer.Status)
	}
	if reads := reader.count(); reads != 1 {
		t.Fatalf("an unknown brk_ token needs exactly one read, got %d", reads)
	}
}

func TestWebhookRefusesDisabledUser(t *testing.T) {
	c := startTestEnv(t)
	alice, token := seed(t, c)
	server := serve(t, c, c, time.Now, fixedBearer)
	_, answer := review(t, server, "Bearer "+testBearer, token)
	want := authenticationv1.UserInfo{Username: "bedrock:alice", UID: string(alice.UID), Groups: []string{"bedrock:ops"}, Extra: map[string]authenticationv1.ExtraValue{
		iamv1.ExtraAPIToken:  {secret.SHA256Hex(token)},
		iamv1.ExtraTokenUser: {"bedrock:alice"},
	}}
	if !answer.Status.Authenticated || !reflect.DeepEqual(answer.Status.User, want) {
		t.Fatalf("enabled user %+v, want %+v", answer.Status, want)
	}
	var stored iamv1.User
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: release.SystemNamespace, Name: "alice"}, &stored); err != nil {
		t.Fatal(err)
	}
	stored.Spec.Disabled = true
	if err := c.Update(context.Background(), &stored); err != nil {
		t.Fatal(err)
	}
	if _, answer := review(t, server, "Bearer "+testBearer, token); answer.Status.Authenticated || answer.Status.User.Username != "" {
		t.Fatalf("disabled user %+v", answer.Status)
	}
	if err := c.Delete(context.Background(), &stored); err != nil {
		t.Fatal(err)
	}
	if _, answer := review(t, server, "Bearer "+testBearer, token); answer.Status.Authenticated {
		t.Fatalf("deleted user %+v", answer.Status)
	}
}

func TestWebhookTouchesLastUsedOncePerMinute(t *testing.T) {
	c := startTestEnv(t)
	_, token := seed(t, c)
	start := time.Now().UTC().Truncate(time.Second)
	var mu sync.Mutex
	now := start
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	moveTo := func(at time.Time) {
		mu.Lock()
		defer mu.Unlock()
		now = at
	}
	server := serve(t, c, c, clock, fixedBearer)
	lastUsed := func() time.Time {
		var stored iamv1.APIToken
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: release.SystemNamespace, Name: secret.SHA256Hex(token)}, &stored); err != nil {
			t.Fatal(err)
		}
		if stored.Status.LastUsed == nil {
			return time.Time{}
		}
		return stored.Status.LastUsed.Time
	}
	steps := []struct {
		at   time.Time
		want time.Time
	}{
		{start, start},
		{start.Add(30 * time.Second), start},
		{start.Add(59 * time.Second), start},
		{start.Add(61 * time.Second), start.Add(61 * time.Second)},
	}
	for _, step := range steps {
		moveTo(step.at)
		if _, answer := review(t, server, "Bearer "+testBearer, token); !answer.Status.Authenticated {
			t.Fatalf("at %v: %+v", step.at, answer.Status)
		}
		if got := lastUsed(); !got.Equal(step.want) {
			t.Fatalf("at %v: lastUsed %v, want %v", step.at, got, step.want)
		}
	}
}

func TestWebhookLogsWhyTheBearerIsUnavailable(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	c := startTestEnv(t)
	_, token := seed(t, c)
	broken := serve(t, c, c, time.Now, func(context.Context) ([]string, error) {
		return nil, errors.New("secret bedrock-authn-webhook-token not found")
	})
	if status, _ := review(t, broken, "Bearer "+testBearer, token); status != http.StatusServiceUnavailable {
		t.Fatalf("unreadable bearer: status %d, want 503", status)
	}
	empty := serve(t, c, c, time.Now, func(context.Context) ([]string, error) { return []string{""}, nil })
	if status, _ := review(t, empty, "Bearer "+testBearer, token); status != http.StatusServiceUnavailable {
		t.Fatalf("empty bearer: status %d, want 503", status)
	}
	written := logs.String()
	if !strings.Contains(written, "bedrock-authn-webhook-token not found") || !strings.Contains(written, "webhook bearer is empty") {
		t.Fatalf("the causes are missing from the log: %s", written)
	}
	if strings.Contains(written, testBearer) || strings.Contains(written, token) {
		t.Fatal("a bearer or a token reached the log")
	}
}

func TestWebhookAcceptsBothBearersDuringAChange(t *testing.T) {
	c := startTestEnv(t)
	_, token := seed(t, c)
	server := serve(t, c, c, time.Now, func(context.Context) ([]string, error) { return []string{testBearer, "previous-bearer", ""}, nil })
	for _, bearer := range []string{testBearer, "previous-bearer"} {
		if status, answer := review(t, server, "Bearer "+bearer, token); status != http.StatusOK || !answer.Status.Authenticated {
			t.Fatalf("%s: status %d %+v", bearer, status, answer.Status)
		}
	}
	for _, authorization := range []string{"Bearer ", "Bearer older-bearer"} {
		if status, _ := review(t, server, authorization, token); status != http.StatusUnauthorized {
			t.Fatalf("%q: status %d, want 401", authorization, status)
		}
	}
}

func TestAPITokensOfAnUnconfirmedFederatedUserAreRefused(t *testing.T) {
	c := startTestEnv(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	user := &iamv1.User{
		ObjectMeta: metav1.ObjectMeta{Name: "dave", Namespace: release.SystemNamespace},
		Spec:       iamv1.UserSpec{Username: "dave", Source: "corp-oidc"},
	}
	provider := &iamv1.IdentityProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "corp-oidc", Namespace: release.SystemNamespace},
		Spec:       iamv1.IdentityProviderSpec{Type: iamv1.IdentityProviderTypeOIDC, OIDC: &iamv1.OIDCProvider{Issuer: "https://issuer.example.test", ClientID: "bedrock"}},
	}
	token, err := secret.NewAPIToken(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	stored := &iamv1.APIToken{
		ObjectMeta: metav1.ObjectMeta{Name: secret.SHA256Hex(token), Namespace: release.SystemNamespace},
		Spec:       iamv1.APITokenSpec{UserRef: "dave"},
	}
	for _, obj := range []client.Object{user, provider, stored} {
		if err := c.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	review := func(verifiedAt time.Time) bool {
		t.Helper()
		var fresh iamv1.User
		if err := c.Get(ctx, client.ObjectKeyFromObject(user), &fresh); err != nil {
			t.Fatal(err)
		}
		fresh.Status.UpstreamVerifiedAt = &metav1.Time{Time: verifiedAt}
		if err := c.Status().Update(ctx, &fresh); err != nil {
			t.Fatal(err)
		}
		return lookup(ctx, c, c, token, now).Authenticated
	}
	if !review(now.Add(-time.Hour)) {
		t.Fatal("the token of a confirmed user must work")
	}
	if review(now.Add(-48 * time.Hour)) {
		t.Fatal("the token of a user that nothing confirmed for 48h must be refused")
	}
	if !review(now) {
		t.Fatal("the token must work again after a good check")
	}
}

func TestTokenWithGrants(t *testing.T) {
	c := startTestEnv(t)
	ctx := context.Background()
	roles := yamlObjects(t, "../../../manifests/86-tenancy/10-project-roles.yaml")
	create := func(objects ...client.Object) {
		t.Helper()
		for _, object := range objects {
			if err := c.Create(ctx, object); err != nil {
				t.Fatalf("create %s: %v", object.GetName(), err)
			}
		}
	}
	create(roles...)
	viv := &iamv1.User{ObjectMeta: metav1.ObjectMeta{Name: "viv", Namespace: release.SystemNamespace}, Spec: iamv1.UserSpec{Username: "viv"}}
	tenant := &iamv1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "acme"},
		Spec:       iamv1.TenantSpec{Network: iamv1.TenantNetworkSpec{VPCCIDR: "10.20.0.0/16"}},
	}
	member := iamv1.ProjectMember{Ref: iamv1.SubjectRef{Kind: iamv1.SubjectKindUser, Name: "viv"}, Role: iamv1.MemberRoleOwner}
	var projects []*iamv1.Project
	for _, name := range []string{"web", "db"} {
		project := &iamv1.Project{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: iamv1.ProjectSpec{TenantRef: "acme", Members: []iamv1.ProjectMember{member}}}
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme-" + name}}
		create(project, namespace)
		for _, binding := range tenancy.DesiredRoleBindings(*project, nil, nil) {
			create(binding.DeepCopy())
		}
		projects = append(projects, project)
	}
	token, err := secret.NewAPIToken(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	stored := &iamv1.APIToken{
		ObjectMeta: metav1.ObjectMeta{Name: secret.SHA256Hex(token), Namespace: release.SystemNamespace},
		Spec: iamv1.APITokenSpec{UserRef: "viv", Grants: []iamv1.TokenGrant{
			{Project: "web", Role: iamv1.MemberRoleViewer},
			{Project: "gone", ProjectUID: "gone", Role: iamv1.MemberRoleOwner},
		}},
	}
	stored.Spec.Grants[0].ProjectUID = projects[0].UID
	create(viv, tenant, stored)
	now := time.Now()
	reviewed := func() authenticationv1.TokenReviewStatus {
		return lookup(ctx, c, c, token, now)
	}
	want := authenticationv1.UserInfo{
		Username: "bedrock:token:" + string(stored.UID),
		UID:      string(stored.UID),
		Groups:   []string{"bedrock:scope:acme-web:viewer"},
		Extra: map[string]authenticationv1.ExtraValue{
			iamv1.ExtraAPIToken:  {stored.Name},
			iamv1.ExtraTokenUser: {"bedrock:viv"},
		},
	}
	got := reviewed()
	if !got.Authenticated || !reflect.DeepEqual(got.User, want) {
		t.Fatalf("kept grants %+v, want %+v", got, want)
	}

	// The API server with the identity of the token.
	may := func(user authenticationv1.UserInfo, verb, namespace string) bool {
		t.Helper()
		review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
			User: user.Username, Groups: append(slices.Clone(user.Groups), "system:authenticated"),
			ResourceAttributes: &authorizationv1.ResourceAttributes{Verb: verb, Group: "compute.cloudyfolks.io", Resource: "virtualmachines", Namespace: namespace},
		}}
		if err := c.Create(ctx, review); err != nil {
			t.Fatal(err)
		}
		return review.Status.Allowed
	}
	waitFor := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(100 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
		}
	}
	waitFor("a viewer token lists VMs of its project", func() bool { return may(got.User, "list", "acme-web") })
	if may(got.User, "create", "acme-web") {
		t.Fatal("a viewer token of an owner must not create")
	}
	if may(got.User, "list", "acme-db") {
		t.Fatal("a token must have no right in a project without a grant")
	}

	projects[0].Spec.Members = nil
	if err := c.Update(ctx, projects[0]); err != nil {
		t.Fatal(err)
	}
	lost := reviewed()
	if !lost.Authenticated || len(lost.User.Groups) != 0 {
		t.Fatalf("a removed member %+v, want no groups", lost)
	}
	if may(lost.User, "list", "acme-web") {
		t.Fatal("a removed member must lose the rights of the token")
	}

	// The reviews wrote the last use.
	if err := c.Get(ctx, client.ObjectKeyFromObject(stored), stored); err != nil {
		t.Fatal(err)
	}
	past := metav1.NewTime(now.Add(-time.Second))
	stored.Spec.ExpiresAt = &past
	if err := c.Update(ctx, stored); err != nil {
		t.Fatal(err)
	}
	if status := reviewed(); status.Authenticated {
		t.Fatalf("an expired token %+v", status)
	}
	stored.Spec.ExpiresAt = nil
	viv.Spec.Disabled = true
	for _, object := range []client.Object{stored, viv} {
		if err := c.Update(ctx, object); err != nil {
			t.Fatal(err)
		}
	}
	if status := reviewed(); status.Authenticated {
		t.Fatalf("a token of a disabled user %+v", status)
	}
}

func TestGrantsOfATokenDoNotChange(t *testing.T) {
	c := startTestEnv(t)
	ctx := context.Background()
	viewer := []iamv1.TokenGrant{{Project: "web", ProjectUID: "web", Role: iamv1.MemberRoleViewer}}
	token := func(name string, grants []iamv1.TokenGrant) *iamv1.APIToken {
		object := &iamv1.APIToken{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: release.SystemNamespace},
			Spec:       iamv1.APITokenSpec{UserRef: "viv", Grants: grants},
		}
		if err := c.Create(ctx, object); err != nil {
			t.Fatal(err)
		}
		return object
	}
	full, limited := token("full", nil), token("limited", viewer)
	full.Spec.Grants = viewer
	if err := c.Update(ctx, full); !apierrors.IsInvalid(err) {
		t.Fatalf("add grants: %v", err)
	}
	limited.Spec.Grants = nil
	if err := c.Update(ctx, limited); !apierrors.IsInvalid(err) {
		t.Fatalf("remove grants: %v", err)
	}
	limited.Spec.Grants = []iamv1.TokenGrant{{Project: "web", ProjectUID: "web", Role: iamv1.MemberRoleOwner}}
	if err := c.Update(ctx, limited); !apierrors.IsInvalid(err) {
		t.Fatalf("change grants: %v", err)
	}
	twice := &iamv1.APIToken{
		ObjectMeta: metav1.ObjectMeta{Name: "twice", Namespace: release.SystemNamespace},
		Spec:       iamv1.APITokenSpec{UserRef: "viv", Grants: append(slices.Clone(viewer), iamv1.TokenGrant{Project: "web", ProjectUID: "web", Role: iamv1.MemberRoleOwner})},
	}
	if err := c.Create(ctx, twice); !apierrors.IsInvalid(err) {
		t.Fatalf("two grants for one project: %v", err)
	}
	unbound := &iamv1.APIToken{
		ObjectMeta: metav1.ObjectMeta{Name: "unbound", Namespace: release.SystemNamespace},
		Spec:       iamv1.APITokenSpec{UserRef: "viv", Grants: []iamv1.TokenGrant{{Project: "web", Role: iamv1.MemberRoleViewer}}},
	}
	if err := c.Create(ctx, unbound); !apierrors.IsInvalid(err) {
		t.Fatalf("a grant without the uid of its project: %v", err)
	}
}

func yamlObjects(t *testing.T, path string) []client.Object {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	var objects []client.Object
	for {
		object := &unstructured.Unstructured{}
		if err := decoder.Decode(object); errors.Is(err, io.EOF) {
			return objects
		} else if err != nil {
			t.Fatal(err)
		}
		if len(object.Object) > 0 {
			objects = append(objects, object)
		}
	}
}
