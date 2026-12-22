package operator

import (
	"os"
	"path/filepath"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	sigyaml "sigs.k8s.io/yaml"
)

func TestOperatorRoleAllowsKubernetesClusters(t *testing.T) {
	role, err := OperatorRole(rbacBundle(t))
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join("..", "..", "manifests", "90-bedrock", "operator-rbac.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var committed rbacv1.ClusterRole
	if err := sigyaml.Unmarshal(body, &committed); err != nil {
		t.Fatal(err)
	}
	for _, candidate := range []rbacv1.ClusterRole{role, committed} {
		for _, want := range []struct{ group, resource, verb string }{
			{"compute.cloudyfolks.io", "kubernetesclusters", "get"},
			{"compute.cloudyfolks.io", "kubernetesclusters", "patch"},
			{"compute.cloudyfolks.io", "kubernetesclusters/status", "patch"},
			{"compute.cloudyfolks.io", "kubernetesclusters/finalizers", "update"},
			{"compute.cloudyfolks.io", "virtualmachines", "create"},
			{"k0smotron.io", "clusters", "create"},
			{"k0smotron.io", "clusters", "patch"},
			{"k0smotron.io", "clusters", "delete"},
			{"k0smotron.io", "clusters", "watch"},
			{"k0smotron.io", "jointokenrequests", "create"},
			{"k0smotron.io", "jointokenrequests", "get"},
			{"k0smotron.io", "jointokenrequests", "delete"},
			{"apps", "statefulsets", "get"},
			{"apps", "statefulsets", "watch"},
			{"apps", "statefulsets", "patch"},
			{"", "persistentvolumeclaims", "list"},
			{"", "persistentvolumeclaims", "watch"},
			{"", "secrets", "get"},
			{"", "secrets", "create"},
			{"", "secrets", "delete"},
			{"", "secrets", "patch"},
		} {
			if !allows(candidate, want.group, want.resource, want.verb) {
				t.Errorf("the role must allow %s %s/%s (run the release rbac command)", want.verb, want.group, want.resource)
			}
		}
		if allows(candidate, "", "secrets", "watch") {
			t.Error("the role must not watch Secrets")
		}
	}
}

func TestOperatorRoleHasTheHandKeptListOfVerbsTheClusterControllerUses(t *testing.T) {
	role, err := OperatorRole(rbacBundle(t))
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join("..", "..", "manifests", "90-bedrock", "operator-rbac.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var committed rbacv1.ClusterRole
	if err := sigyaml.Unmarshal(body, &committed); err != nil {
		t.Fatal(err)
	}
	used := []struct {
		group, resource string
		verbs           []string
	}{
		{"k0smotron.io", "clusters", []string{"get", "list", "watch", "create", "patch", "delete"}},
		{"k0smotron.io", "jointokenrequests", []string{"get", "list", "watch", "create", "patch", "delete"}},
		{"apps", "statefulsets", []string{"get", "list", "watch", "patch"}},
		{"", "persistentvolumeclaims", []string{"get", "list", "watch"}},
		{"", "pods", []string{"get", "list", "watch"}},
		{"", "secrets", []string{"get", "create", "patch", "delete"}},
		{"", "namespaces", []string{"get", "list", "watch"}},
		{"compute.cloudyfolks.io", "kubernetesclusters", []string{"get", "list", "watch", "update", "patch"}},
		{"compute.cloudyfolks.io", "kubernetesclusters/status", []string{"update", "patch"}},
		{"compute.cloudyfolks.io", "kubernetesclusters/finalizers", []string{"update"}},
		{"compute.cloudyfolks.io", "virtualmachines", []string{"get", "list", "watch", "create", "patch", "delete"}},
		{"compute.cloudyfolks.io", "containers", []string{"list"}},
		{"network.cloudyfolks.io", "subnets", []string{"get", "list", "watch"}},
		{"network.cloudyfolks.io", "securitygroups", []string{"get", "list", "watch"}},
		{"network.cloudyfolks.io", "networks", []string{"get"}},
		{"platform.cloudyfolks.io", "addons", []string{"get", "list", "watch"}},
		{"platform.cloudyfolks.io", "settings", []string{"get", "list", "watch"}},
		{"fabric.cloudyfolks.io", "ips", []string{"list", "watch"}},
		{"fabric.cloudyfolks.io", "vips", []string{"get", "create", "patch", "delete"}},
		{"fabric.cloudyfolks.io", "switch-lb-rules", []string{"get", "create", "patch", "delete"}},
		{"fabric.cloudyfolks.io", "subnets", []string{"get"}},
		{"policy", "poddisruptionbudgets", []string{"get", "create", "patch", "delete"}},
		{"platform.cloudyfolks.io", "hosts", []string{"list"}},
		{"apps", "deployments", []string{"get"}},
		{"", "pods/eviction", []string{"create"}},
	}
	for _, candidate := range []rbacv1.ClusterRole{role, committed} {
		for _, entry := range used {
			for _, verb := range entry.verbs {
				if !allows(candidate, entry.group, entry.resource, verb) {
					t.Errorf("the cluster controller uses %s on %s/%s: the role lacks it (run the release rbac command)", verb, entry.group, entry.resource)
				}
			}
		}
	}
}
