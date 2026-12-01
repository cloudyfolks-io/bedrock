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
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
)

func TestServerInstantiatesBuildConfig(t *testing.T) {
	const namespace = "buildconfig-test"
	const restricted = "buildconfig-restricted"
	const group = "bedrock.cloudyfolks.io"
	const configPath = bedrockAPIPrefix + "namespaces/" + namespace + "/buildconfigs/shop"
	fx := newServerFixture(t, "lab.example")
	c := testClient
	recipeRead := rbacv1.PolicyRule{
		APIGroups: []string{group}, Resources: []string{"buildconfigs"}, Verbs: []string{"get"}, ResourceNames: []string{"shop", "denied"},
	}
	instantiate := rbacv1.PolicyRule{
		APIGroups: []string{group}, Resources: []string{"buildconfigs/instantiate"}, Verbs: []string{"create"}, ResourceNames: []string{"shop", "buildpacks"},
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
			Namespace: namespace, Group: group, Resource: "buildconfigs", Subresource: "instantiate", Verb: "create", Name: "shop",
		})
	}
	grant(namespace, recipeRead, instantiate, rbacv1.PolicyRule{
		APIGroups: []string{group}, Resources: []string{"builds"}, Verbs: []string{"create"},
	})
	grant(restricted, recipeRead, instantiate)
	spec := v1alpha1.BuildSpec{
		Source: v1alpha1.BuildSource{Git: v1alpha1.BuildGitSource{
			URL: "https://git.test/acme/shop.git", Revision: "main", SecretRef: "git-credentials",
		}},
		Output:  v1alpha1.BuildOutput{Image: "registry.test/acme/shop:1", PushSecretRef: "registry-credentials"},
		Network: v1alpha1.BuildNetwork{SubnetRef: "default"},
	}
	config := &v1alpha1.BuildConfig{ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: namespace}, Spec: spec}
	if err := c.Create(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	if config.Spec.Type != v1alpha1.BuildTypeDockerfile || config.Spec.Size != "m" || config.Spec.DockerfilePath != "Dockerfile" {
		t.Fatalf("recipe defaults: %+v", config.Spec)
	}
	createIfMissing(t,
		&v1alpha1.BuildConfig{ObjectMeta: metav1.ObjectMeta{Name: "denied", Namespace: namespace}, Spec: spec},
		&v1alpha1.BuildConfig{ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: restricted}, Spec: spec},
	)
	buildpacks := &v1alpha1.BuildConfig{ObjectMeta: metav1.ObjectMeta{Name: "buildpacks", Namespace: namespace}, Spec: spec}
	buildpacks.Spec.Type = v1alpha1.BuildTypeBuildpacks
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
	for _, header := range []string{"Impersonate-User", "Impersonate-Group", "Impersonate-Uid", "impersonate-extra-scope"} {
		t.Run(header, func(t *testing.T) {
			expect(t, configPath+"/instantiate", "impersonated", jwtShapedAlice, http.Header{header: {"unprivileged"}}, http.StatusBadRequest, `"error":"impersonation_not_supported"`)
		})
	}
	// Static-token envtest rejects this JWT-shaped token as it would an expired token.
	expect(t, configPath+"/instantiate", "expired", "jwt.expired.alice", nil, http.StatusUnauthorized, `"reason":"Unauthorized"`)
	post(configPath+"/instantiate?dryRun=All", "dry-run", http.StatusBadRequest)
	post(configPath+"/instantiate", strings.Repeat("a", 53), http.StatusBadRequest)
	for _, namespace := range []string{namespace, restricted} {
		var builds v1alpha1.BuildList
		if err := c.List(t.Context(), &builds, client.InNamespace(namespace)); err != nil || len(builds.Items) != 0 {
			t.Fatalf("recipe creation or rejected start produced a Build in %s: %v, %v", namespace, builds.Items, err)
		}
	}

	var first v1alpha1.Build
	result := post(configPath+"/instantiate", "shop-1", http.StatusCreated)
	if err := json.Unmarshal([]byte(result), &first); err != nil {
		t.Fatal(err)
	}
	if first.APIVersion != v1alpha1.GroupVersion.String() || first.Kind != "Build" ||
		first.Name != "shop-1" || first.Namespace != namespace || first.UID == "" ||
		!reflect.DeepEqual(first.Spec, config.Spec) || len(first.OwnerReferences) != 0 ||
		first.Annotations["bedrock.cloudyfolks.io/build-config-uid"] != string(config.UID) {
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
	config.Spec.Source.Git.Revision = "next"
	if err := c.Update(t.Context(), config); err != nil {
		t.Fatalf("update reusable recipe: %v", err)
	}
	post(configPath+"/instantiate", "shop-2", http.StatusCreated)
	if err := c.Delete(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	post(configPath+"/instantiate", "shop-3", http.StatusNotFound)
	for name, revision := range map[string]string{"shop-1": "main", "shop-2": "next", "concurrent": "main"} {
		var run v1alpha1.Build
		if err := c.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: name}, &run); err != nil || run.Spec.Source.Git.Revision != revision {
			t.Fatalf("Build %s after recipe update and deletion: %+v, %v", name, run.Spec, err)
		}
	}
}
