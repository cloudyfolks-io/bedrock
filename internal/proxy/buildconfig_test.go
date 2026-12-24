package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	auditv1 "k8s.io/apiserver/pkg/apis/audit/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

func TestServerInstantiatesBuildConfig(t *testing.T) {
	const namespace = "buildconfig-test"
	const restricted = "buildconfig-restricted"

	configPath := "/apis/" + computev1.GroupVersion.String() + "/namespaces/" + namespace + "/buildconfigs/shop"
	fx := newServerFixture(t, "lab.example")
	c := testClient
	recipeRead := rbacv1.PolicyRule{
		APIGroups: []string{"compute.cloudyfolks.io"}, Resources: []string{"buildconfigs"}, Verbs: []string{"get"}, ResourceNames: []string{"shop", "denied"},
	}
	instantiate := rbacv1.PolicyRule{
		APIGroups: []string{"compute.cloudyfolks.io"}, Resources: []string{"buildconfigs/instantiate"}, Verbs: []string{"create"}, ResourceNames: []string{"shop", "buildpacks"},
	}
	grant := func(namespace string, rules ...rbacv1.PolicyRule) {
		t.Helper()
		const role = "starter"
		createIfMissing(t,
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}},
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: role, Namespace: namespace}, Rules: rules},
			&rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: role, Namespace: namespace},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role},
				Subjects:   []rbacv1.Subject{{Kind: "User", Name: "bedrock:alice", APIGroup: rbacv1.GroupName}},
			},
		)
		waitForAccess(t, jwtShapedAlice, authorizationv1.ResourceAttributes{
			Namespace: namespace, Group: "compute.cloudyfolks.io", Resource: "buildconfigs", Subresource: "instantiate", Verb: "create", Name: "shop",
		})
	}
	grant(namespace, recipeRead, instantiate, rbacv1.PolicyRule{
		APIGroups: []string{"compute.cloudyfolks.io"}, Resources: []string{"builds"}, Verbs: []string{"create"},
	})
	grant(restricted, recipeRead, instantiate)
	spec := computev1.BuildConfigSpec{BuildSpec: computev1.BuildSpec{
		Source: computev1.BuildSource{Git: computev1.BuildGitSource{
			URL: "https://git.test/acme/shop.git", Revision: "main", SecretRef: "git-credentials",
		}},
		Output:  computev1.BuildOutput{Image: "registry.test/acme/shop:1", PushSecretRef: "registry-credentials"},
		Network: computev1.BuildNetwork{SubnetRef: "default"},
	}}
	config := &computev1.BuildConfig{ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: namespace}, Spec: spec}
	if err := c.Create(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	if config.Spec.Type != computev1.BuildTypeDockerfile || config.Spec.Size != "m" || config.Spec.DockerfilePath != "Dockerfile" ||
		config.Spec.SuccessfulBuildsHistoryLimit == nil || *config.Spec.SuccessfulBuildsHistoryLimit != 5 ||
		config.Spec.FailedBuildsHistoryLimit == nil || *config.Spec.FailedBuildsHistoryLimit != 5 {
		t.Fatalf("recipe defaults: %+v", config.Spec)
	}
	for name, invalid := range map[string]func(*computev1.BuildConfig){
		strings.Repeat("n", 64): func(*computev1.BuildConfig) {},
		"dotted.name":           func(*computev1.BuildConfig) {},
		"negative-history":      func(c *computev1.BuildConfig) { c.Spec.FailedBuildsHistoryLimit = ptr.To(int32(-1)) },
		"huge-history":          func(c *computev1.BuildConfig) { c.Spec.SuccessfulBuildsHistoryLimit = ptr.To(int32(101)) },
	} {
		bad := &computev1.BuildConfig{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Spec: spec}
		invalid(bad)
		if err := c.Create(t.Context(), bad); !apierrors.IsInvalid(err) {
			t.Fatalf("BuildConfig %s must be refused: %v", name, err)
		}
	}
	createIfMissing(t,
		&computev1.BuildConfig{ObjectMeta: metav1.ObjectMeta{Name: "denied", Namespace: namespace}, Spec: spec},
		&computev1.BuildConfig{ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: restricted}, Spec: spec},
	)
	buildpacks := &computev1.BuildConfig{ObjectMeta: metav1.ObjectMeta{Name: "buildpacks", Namespace: namespace}, Spec: spec}
	buildpacks.Spec.Type = computev1.BuildTypeBuildpacks
	if err := c.Create(t.Context(), buildpacks); !apierrors.IsInvalid(err) {
		t.Fatalf("Buildpacks recipe: %v", err)
	}
	request := func(t *testing.T, path, name, token string, headers http.Header) (int, string) {
		t.Helper()
		body, err := json.Marshal(map[string]string{"name": name})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fx.front.URL+path, strings.NewReader(string(body)))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "api.lab.example"
		for name, values := range headers {
			req.Header[name] = values
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := fx.http.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode, bodyOf(t, resp)
	}
	expect := func(t *testing.T, path, name, token string, headers http.Header, status int, contains string) string {
		t.Helper()
		code, result := request(t, path, name, token, headers)
		if code != status || !strings.Contains(result, contains) {
			t.Fatalf("POST %s = %d %s, want status %d and body containing %q", path, code, result, status, contains)
		}
		return result
	}
	post := func(path, name string, status int) string {
		t.Helper()
		return expect(t, path, name, jwtShapedAlice, nil, status, "")
	}
	post(strings.Replace(configPath, namespace, "default", 1)+"/instantiate", "other", http.StatusForbidden)
	post(strings.Replace(configPath, "/shop", "/buildpacks", 1)+"/instantiate", "unreadable", http.StatusForbidden)
	expect(t, strings.Replace(configPath, "/shop", "/denied", 1)+"/instantiate", "denied", jwtShapedAlice, nil, http.StatusForbidden, `"error":"forbidden"`)
	expect(t, strings.Replace(configPath, namespace, restricted, 1)+"/instantiate", "no-build-create", jwtShapedAlice, nil, http.StatusForbidden, `cannot create resource \"builds\"`)
	// The API server decides who may impersonate. Alice may not.
	expect(t, configPath+"/instantiate", "impersonated", jwtShapedAlice, http.Header{"Impersonate-User": {"bedrock:nobody"}}, http.StatusForbidden, `"error":"forbidden"`)
	// Static-token envtest rejects this JWT-shaped token as it would an expired token.
	expect(t, configPath+"/instantiate", "expired", "jwt.expired.alice", nil, http.StatusUnauthorized, `"reason":"Unauthorized"`)
	post(configPath+"/instantiate?dryRun=All", "dry-run", http.StatusBadRequest)
	post(configPath+"/instantiate", strings.Repeat("a", 53), http.StatusBadRequest)
	for _, namespace := range []string{namespace, restricted} {
		var builds computev1.BuildList
		if err := c.List(t.Context(), &builds, client.InNamespace(namespace)); err != nil || len(builds.Items) != 0 {
			t.Fatalf("recipe creation or rejected start produced a Build in %s: %v, %v", namespace, builds.Items, err)
		}
	}

	var first computev1.Build
	result := post(configPath+"/instantiate", "shop-1", http.StatusCreated)
	if err := json.Unmarshal([]byte(result), &first); err != nil {
		t.Fatal(err)
	}
	if first.APIVersion != computev1.GroupVersion.String() || first.Kind != "Build" ||
		first.Name != "shop-1" || first.Namespace != namespace || first.UID == "" ||
		!reflect.DeepEqual(first.Spec, config.Spec.BuildSpec) || len(first.OwnerReferences) != 0 ||
		first.Labels[computev1.LabelBuildConfig] != "shop" ||
		first.Annotations[computev1.AnnotationBuildConfigUID] != string(config.UID) ||
		first.Annotations[computev1.AnnotationBuildConfigGeneration] != "1" {
		t.Fatalf("incorrect recipe snapshot: %s", result)
	}
	post(configPath+"/instantiate", "shop-1", http.StatusConflict)
	results := make(chan int, 2)
	t.Run("concurrent duplicate", func(t *testing.T) {
		for i := range 2 {
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				t.Parallel()
				code, body := request(t, configPath+"/instantiate", "concurrent", jwtShapedAlice, nil)
				if code != http.StatusCreated && code != http.StatusConflict {
					t.Errorf("unexpected response: %d %s", code, body)
				}
				results <- code
			})
		}
	})
	close(results)
	counts := map[int]int{}
	for code := range results {
		counts[code]++
	}
	if counts[http.StatusCreated] != 1 || counts[http.StatusConflict] != 1 {
		t.Fatalf("concurrent starts returned %v, want one 201 and one 409", counts)
	}
	generated := map[string]bool{}
	for range 3 {
		var run computev1.Build
		if err := json.Unmarshal([]byte(post(configPath+"/instantiate", "", http.StatusCreated)), &run); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(run.Name, "shop-") || len(run.Name) != len("shop-")+5 || generated[run.Name] || run.Labels[computev1.LabelBuildConfig] != "shop" {
			t.Fatalf("generated Build name %q after %v", run.Name, generated)
		}
		generated[run.Name] = true
	}
	var stored computev1.Build
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: "shop-1"}, &stored); err != nil {
		t.Fatal(err)
	}
	stored.Spec.Source.Git.Revision = "tampered"
	if err := c.Update(t.Context(), &stored); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "a build is immutable") {
		t.Fatalf("the spec of an instantiated Build must be immutable: %v", err)
	}
	config.Spec.Source.Git.Revision = "next"
	if err := c.Update(t.Context(), config); err != nil {
		t.Fatalf("update reusable recipe: %v", err)
	}
	post(configPath+"/instantiate", "shop-2", http.StatusCreated)
	behalfRights(t)
	expect(t, configPath+"/instantiate", "for-customer", jwtShapedAlice, asSelf("bedrock:alice", "cust-7"), http.StatusCreated, "")
	created := auditEvent(t, func(e auditv1.Event) bool {
		return e.Verb == "create" && e.ObjectRef.Resource == "builds" && e.ImpersonatedUser != nil
	})
	if got := created.ImpersonatedUser.Extra[iamv1.ExtraOnBehalfOf]; len(got) != 1 || got[0] != "cust-7" || created.User.Username != "bedrock:alice" {
		t.Errorf("the create of the Build: user %+v, impersonated %+v", created.User, created.ImpersonatedUser)
	}
	if err := c.Delete(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	post(configPath+"/instantiate", "shop-3", http.StatusNotFound)
	for name, revision := range map[string]string{"shop-1": "main", "shop-2": "next", "concurrent": "main"} {
		var run computev1.Build
		if err := c.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: name}, &run); err != nil || run.Spec.Source.Git.Revision != revision {
			t.Fatalf("Build %s after recipe update and deletion: %+v, %v", name, run.Spec, err)
		}
	}
}

func TestBuildFromConfigKeepsGeneratedNamesInsideTheBuildNameLimit(t *testing.T) {
	for _, name := range []string{"shop", strings.Repeat("a", 46), strings.Repeat("a", 45) + "-b", strings.Repeat("a", 63)} {
		config := computev1.BuildConfig{ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: name, UID: "uid-1", Generation: 3}}
		config.Spec.Timeout = &metav1.Duration{Duration: 60}
		build := BuildFromConfig(config, "")
		if build.Name != "" || len(build.GenerateName)+generatedSuffixLength > maxBuildNameLength || !strings.HasSuffix(build.GenerateName, "-") || strings.HasSuffix(build.GenerateName, "--") {
			t.Errorf("%s: generateName %q", name, build.GenerateName)
		}
		if build.Namespace != "acme" || build.Labels[computev1.LabelBuildConfig] != name || build.Annotations[computev1.AnnotationBuildConfigUID] != "uid-1" || build.Annotations[computev1.AnnotationBuildConfigGeneration] != "3" {
			t.Errorf("%s: provenance %v %v", name, build.Labels, build.Annotations)
		}
		build.Spec.Timeout.Duration = 1
		if config.Spec.Timeout.Duration != 60 {
			t.Errorf("%s: the Build shares the timeout pointer of the BuildConfig", name)
		}
	}
	if named := BuildFromConfig(computev1.BuildConfig{ObjectMeta: metav1.ObjectMeta{Name: "shop"}}, "shop-7"); named.Name != "shop-7" || named.GenerateName != "" {
		t.Errorf("named Build %q %q", named.Name, named.GenerateName)
	}
}
