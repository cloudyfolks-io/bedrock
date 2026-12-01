package proxy

import (
	"encoding/json"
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
	const group = "bedrock.cloudyfolks.io"
	const configPath = bedrockAPIPrefix + "namespaces/" + namespace + "/buildconfigs/shop"
	fx := newServerFixture(t, "lab.example")
	c := testClient
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "starter", Namespace: namespace},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{group}, Resources: []string{"buildconfigs/instantiate"}, Verbs: []string{"create"}},
			{APIGroups: []string{group}, Resources: []string{"buildconfigs"}, Verbs: []string{"get"}, ResourceNames: []string{"shop"}},
			{APIGroups: []string{group}, Resources: []string{"builds"}, Verbs: []string{"create"}},
		},
	}
	createIfMissing(t,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}},
		role,
		&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: role.Name, Namespace: namespace},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
			Subjects:   []rbacv1.Subject{{Kind: "User", Name: "bedrock:alice", APIGroup: rbacv1.GroupName}},
		},
	)
	waitForAccess(t, jwtShapedAlice, authorizationv1.ResourceAttributes{
		Namespace: namespace, Group: group, Resource: "buildconfigs", Subresource: "instantiate", Verb: "create", Name: "shop",
	})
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
	buildpacks := &v1alpha1.BuildConfig{ObjectMeta: metav1.ObjectMeta{Name: "buildpacks", Namespace: namespace}, Spec: spec}
	buildpacks.Spec.Type = v1alpha1.BuildTypeBuildpacks
	if err := c.Create(t.Context(), buildpacks); !apierrors.IsInvalid(err) {
		t.Fatalf("Buildpacks recipe: %v", err)
	}
	var builds v1alpha1.BuildList
	if err := c.List(t.Context(), &builds, client.InNamespace(namespace)); err != nil || len(builds.Items) != 0 {
		t.Fatalf("creating recipes created a Build: %v, %v", builds.Items, err)
	}
	post := func(path, name string, status int) string {
		t.Helper()
		body, err := json.Marshal(map[string]string{"name": name})
		if err != nil {
			t.Fatal(err)
		}
		resp := fx.call(t, http.MethodPost, "api.lab.example", path, http.Header{
			"Authorization": {"Bearer " + jwtShapedAlice}, "Content-Type": {"application/json"},
		}, strings.NewReader(string(body)))
		result := bodyOf(t, resp)
		if resp.StatusCode != status {
			t.Fatalf("POST %s = %d, want %d: %s", path, resp.StatusCode, status, result)
		}
		return result
	}
	post(strings.Replace(configPath, namespace, "default", 1)+"/instantiate", "other", http.StatusForbidden)
	post(strings.Replace(configPath, "/shop", "/buildpacks", 1)+"/instantiate", "unreadable", http.StatusForbidden)
	post(configPath+"/instantiate?dryRun=All", "dry-run", http.StatusBadRequest)
	post(configPath+"/instantiate", strings.Repeat("a", 53), http.StatusBadRequest)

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
	config.Spec.Source.Git.Revision = "next"
	if err := c.Update(t.Context(), config); err != nil {
		t.Fatalf("update reusable recipe: %v", err)
	}
	post(configPath+"/instantiate", "shop-2", http.StatusCreated)
	if err := c.Delete(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	post(configPath+"/instantiate", "shop-3", http.StatusNotFound)
	for name, revision := range map[string]string{"shop-1": "main", "shop-2": "next"} {
		var run v1alpha1.Build
		if err := c.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: name}, &run); err != nil || run.Spec.Source.Git.Revision != revision {
			t.Fatalf("Build %s after recipe update and deletion: %+v, %v", name, run.Spec, err)
		}
	}
}
