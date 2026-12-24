package registry

import (
	"context"
	"errors"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/registry/tokenserver"
)

// reviews stands in for the API server's authentication and authorization.
type reviews struct {
	tokens  map[string]authenticationv1.UserInfo
	allowed map[string][]string // user -> "verb resource namespace/name"
	asked   []string
	fail    error
}

func (r *reviews) create(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
	if r.fail != nil {
		return r.fail
	}
	switch review := obj.(type) {
	case *authenticationv1.TokenReview:
		user, ok := r.tokens[review.Spec.Token]
		review.Status = authenticationv1.TokenReviewStatus{Authenticated: ok, User: user}
	case *authorizationv1.SubjectAccessReview:
		attributes := review.Spec.ResourceAttributes
		ask := attributes.Verb + " " + attributes.Resource + " " + attributes.Namespace + "/" + attributes.Name
		r.asked = append(r.asked, review.Spec.User+": "+ask)
		review.Status.Allowed = bedrockapi.Serves(attributes.Group) && slices.Contains(r.allowed[review.Spec.User], ask)
	default:
		return c.Create(ctx, obj, opts...)
	}
	return nil
}

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		corev1.AddToScheme, appsv1.AddToScheme, batchv1.AddToScheme, networkingv1.AddToScheme, policyv1.AddToScheme, authenticationv1.AddToScheme, authorizationv1.AddToScheme, bedrockapi.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	return scheme
}

func fakeCluster(t *testing.T, access *reviews, objects ...client.Object) client.Client {
	t.Helper()
	builder := fake.NewClientBuilder().WithScheme(testScheme(t)).
		WithStatusSubresource(&platformv1.Addon{}, &registryv1.Registry{}, &registryv1.RegistryCredential{}).
		WithObjects(objects...)
	if access != nil {
		builder = builder.WithInterceptorFuncs(interceptor.Funcs{Create: access.create})
	}
	return builder.Build()
}

func namespace(name, uid string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid)}}
}

// registry is a Registry whose path the controller has set.
func registry(ns, name, uid string) *registryv1.Registry {
	return &registryv1.Registry{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID(uid)},
		Status:     registryv1.RegistryStatus{Path: ns + "/" + name},
	}
}

func robot(ns, name, uid, registryName, permission, password string) []client.Object {
	return []client.Object{
		&registryv1.RegistryCredential{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID(uid)},
			Spec:       registryv1.RegistryCredentialSpec{RegistryRef: registryv1.RegistryReference{Name: registryName}, Permission: permission},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: verifierName(uid)},
			Data:       map[string][]byte{verifierKey: verifierOf([]byte(password))},
		},
	}
}

func permissions(t *testing.T, identity tokenserver.Identity, namespaces ...string) []string {
	t.Helper()
	var got []string
	for _, name := range namespaces {
		permission, err := identity.Authorize(name)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, permission)
	}
	return got
}

func TestRobotLoginIsBoundToItsRegistry(t *testing.T) {
	acme := registry("acme", "images", "reg-a")
	other := registry("globex", "images", "reg-b")
	objects := []client.Object{namespace("acme", "ns-a"), namespace("globex", "ns-b"), acme, other}
	objects = append(objects, robot("acme", "ci", "cred-a", "images", "pushPull", "s3cret-a")...)
	objects = append(objects, robot("acme", "reader", "cred-r", "images", "pull", "s3cret-r")...)
	objects = append(objects, robot("acme", "orphan", "cred-o", "gone", "pushPull", "s3cret-o")...)
	cluster := fakeCluster(t, &reviews{fail: errors.New("a robot login must not reach the API server reviews")}, objects...)
	directory := &Directory{Reader: cluster, Reviews: cluster}
	mine, theirs := "acme/images", "globex/images"

	identity, err := directory.Authenticate(t.Context(), "robot+acme+ci", "s3cret-a")
	if err != nil || identity.Subject != "robot+acme+ci" {
		t.Fatalf("identity %+v: %v", identity, err)
	}
	if got := permissions(t, identity, mine, theirs, SeedNamespace, "library"); !slices.Equal(got, []string{"pushPull", "", "pull", ""}) {
		t.Fatalf("pushPull robot holds %q", got)
	}
	identity, err = directory.Authenticate(t.Context(), "robot+acme+reader", "s3cret-r")
	if err != nil {
		t.Fatal(err)
	}
	if got := permissions(t, identity, mine, theirs); !slices.Equal(got, []string{"pull", ""}) {
		t.Fatalf("pull robot holds %q", got)
	}
	identity, err = directory.Authenticate(t.Context(), "robot+acme+orphan", "s3cret-o")
	if err != nil {
		t.Fatal(err)
	}
	if got := permissions(t, identity, mine, theirs, SeedNamespace); !slices.Equal(got, []string{"", "", "pull"}) {
		t.Fatalf("a robot without a Registry holds %q", got)
	}

	for _, login := range [][2]string{
		{"robot+acme+ci", "s3cret-r"}, {"robot+acme+ci", ""}, {"robot+acme+missing", "s3cret-a"},
		{"robot+globex+ci", "s3cret-a"}, {"robot+acme", "s3cret-a"}, {"robot++ci", "s3cret-a"}, {"robot+acme+ci+x", "s3cret-a"},
	} {
		if _, err := directory.Authenticate(t.Context(), login[0], login[1]); !errors.Is(err, tokenserver.ErrUnauthenticated) {
			t.Errorf("login %q: %v", login, err)
		}
	}
}

func TestRobotLoginStopsWithItsDigestOrItsObject(t *testing.T) {
	objects := []client.Object{namespace("acme", "ns-a"), registry("acme", "images", "reg-a")}
	objects = append(objects, robot("acme", "ci", "cred-a", "images", "pushPull", "s3cret-a")...)
	cluster := fakeCluster(t, nil, objects...)
	directory := &Directory{Reader: cluster, Reviews: cluster}
	if _, err := directory.Authenticate(t.Context(), "robot+acme+ci", "s3cret-a"); err != nil {
		t.Fatal(err)
	}
	// A credential with the same name but a new UID must not inherit the login.
	recreated := objects[2].DeepCopyObject().(*registryv1.RegistryCredential)
	if err := cluster.Delete(t.Context(), objects[2]); err != nil {
		t.Fatal(err)
	}
	recreated.UID, recreated.ResourceVersion = "cred-new", ""
	if err := cluster.Create(t.Context(), recreated); err != nil {
		t.Fatal(err)
	}
	if _, err := directory.Authenticate(t.Context(), "robot+acme+ci", "s3cret-a"); !errors.Is(err, tokenserver.ErrUnauthenticated) {
		t.Fatalf("a recreated credential kept the old password: %v", err)
	}
	short := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: verifierName("cred-new")}, Data: map[string][]byte{verifierKey: nil}}
	if err := cluster.Create(t.Context(), short); err != nil {
		t.Fatal(err)
	}
	if _, err := directory.Authenticate(t.Context(), "robot+acme+ci", ""); !errors.Is(err, tokenserver.ErrUnauthenticated) {
		t.Fatalf("an empty digest accepted a login: %v", err)
	}
}

func TestUserLoginFollowsTheAPIServer(t *testing.T) {
	acme := registry("acme", "images", "reg-a")
	mine := "acme/images"
	access := &reviews{
		tokens: map[string]authenticationv1.UserInfo{
			"token-editor": {Username: "erin", Groups: []string{"bedrock:acme-editors"}},
			"token-viewer": {Username: "vic"},
			"token-owner":  {Username: "olga"},
			"token-admin":  {Username: "root"},
		},
		allowed: map[string][]string{
			"erin": {"get registries acme/images", "update registries acme/images"},
			"vic":  {"get registries acme/images"},
			"olga": {"get registries acme/images", "update registries acme/images", "delete registries acme/images"},
			"root": {"update addons /" + addons.Registry},
		},
	}
	cluster := fakeCluster(t, access, namespace("acme", "ns-a"), acme)
	directory := &Directory{Reader: cluster, Reviews: cluster}
	for bearer, want := range map[string][]string{
		"token-editor": {"pushPull", "pull", ""},
		"token-viewer": {"pull", "pull", ""},
		"token-owner":  {"manage", "pull", ""},
		"token-admin":  {"", "manage", ""},
	} {
		// The username of a token login is a hint only.
		identity, err := directory.Authenticate(t.Context(), "anything", bearer)
		if err != nil {
			t.Fatal(err)
		}
		if identity.Subject != access.tokens[bearer].Username {
			t.Errorf("%s: subject %q", bearer, identity.Subject)
		}
		if got := permissions(t, identity, mine, SeedNamespace, "acme/missing"); !slices.Equal(got, want) {
			t.Errorf("%s holds %q, want %q", bearer, got, want)
		}
	}
	if _, err := directory.Authenticate(t.Context(), "erin", "token-unknown"); !errors.Is(err, tokenserver.ErrUnauthenticated) {
		t.Fatalf("an unknown token: %v", err)
	}
	access.fail = errors.New("the API server is down")
	if _, err := directory.Authenticate(t.Context(), "erin", "token-editor"); err == nil || errors.Is(err, tokenserver.ErrUnauthenticated) {
		t.Fatalf("a failed review must not look like a wrong password: %v", err)
	}
}

func TestNoLoginReachesARegistryBeforeItsPathIsSet(t *testing.T) {
	unset := registry("acme", "images", "reg-a")
	unset.Status.Path = ""
	foreign := registry("acme", "tools", "reg-t")
	foreign.Status.Path = "globex/images"
	now := metav1.Now()
	deleted := registry("acme", "old", "reg-o")
	deleted.DeletionTimestamp, deleted.Finalizers = &now, []string{"test/held"}
	access := &reviews{
		tokens:  map[string]authenticationv1.UserInfo{"token-owner": {Username: "olga"}},
		allowed: map[string][]string{"olga": {"delete registries acme/images", "delete registries acme/tools", "delete registries acme/old"}},
	}
	objects := []client.Object{namespace("acme", "ns-a"), unset, foreign, deleted}
	objects = append(objects, robot("acme", "ci", "cred-a", "images", "manage", "s3cret")...)
	objects = append(objects, robot("acme", "t", "cred-t", "tools", "manage", "s3cret")...)
	cluster := fakeCluster(t, access, objects...)
	directory := &Directory{Reader: cluster, Reviews: cluster}
	for login, password := range map[string]string{"robot+acme+ci": "s3cret", "robot+acme+t": "s3cret", "olga": "token-owner"} {
		identity, err := directory.Authenticate(t.Context(), login, password)
		if err != nil {
			t.Fatal(err)
		}
		if got := permissions(t, identity, "acme/images", "acme/tools", "acme/old", "globex/images"); !slices.Equal(got, []string{"", "", "", ""}) {
			t.Errorf("%s holds %q", login, got)
		}
	}
}

func TestASuspendedProjectIsNoRegistryWriter(t *testing.T) {
	mine := "acme/images"
	access := &reviews{
		tokens: map[string]authenticationv1.UserInfo{
			"token-owner":  {Username: "bedrock:olga"},
			"token-viewer": {Username: "bedrock:vic"},
			"token-none":   {Username: "bedrock:nobody"},
			"token-admin":  {Username: "bedrock:root"},
			"token-behalf": {Username: "bedrock:root", Extra: map[string]authenticationv1.ExtraValue{iamv1.ExtraOnBehalfOf: {"cust-7"}}},
		},
		allowed: map[string][]string{
			"bedrock:olga": {"get registries acme/images", "update registries acme/images", "delete registries acme/images"},
			"bedrock:vic":  {"get registries acme/images"},
			"bedrock:root": {"get registries acme/images", "update registries acme/images", "delete registries acme/images", "suspend projects /"},
		},
	}
	suspended := namespace("acme", "ns-a")
	suspended.Labels = map[string]string{commonv1.LabelSuspended: "true"}
	objects := []client.Object{suspended, registry("acme", "images", "reg-a")}
	objects = append(objects, robot("acme", "ci", "cred-a", "images", "pushPull", "s3cret-a")...)
	cluster := fakeCluster(t, access, objects...)
	directory := &Directory{Reader: cluster, Reviews: cluster}

	if _, err := directory.Authenticate(t.Context(), "robot+acme+ci", "s3cret-a"); !errors.Is(err, tokenserver.ErrUnauthenticated) {
		t.Errorf("robot of a suspended project: %v", err)
	}
	for bearer, want := range map[string]string{
		"token-owner": "pull", "token-viewer": "pull", "token-none": "", "token-admin": "manage", "token-behalf": "pull",
	} {
		identity, err := directory.Authenticate(t.Context(), "user", bearer)
		if err != nil {
			t.Fatal(err)
		}
		if got := permissions(t, identity, mine)[0]; got != want {
			t.Errorf("%s holds %q, want %q", bearer, got, want)
		}
	}
}
