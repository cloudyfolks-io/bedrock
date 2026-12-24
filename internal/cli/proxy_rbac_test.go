package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/util/yaml"

	"github.com/cloudyfolks-io/bedrock/internal/compute"
	"github.com/cloudyfolks-io/bedrock/internal/container"
	"github.com/cloudyfolks-io/bedrock/internal/database"
	"github.com/cloudyfolks-io/bedrock/internal/images"
)

func proxyBaseRole(t *testing.T) rbacv1.ClusterRole {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "manifests", "88-proxy", "10-rbac.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	for {
		var role rbacv1.ClusterRole
		if err := decoder.Decode(&role); err == io.EOF {
			t.Fatal("no bedrock-proxy-base ClusterRole")
		} else if err != nil {
			t.Fatal(err)
		}
		if role.Kind == "ClusterRole" && role.Name == "bedrock-proxy-base" {
			return role
		}
	}
}

func ruleKeys(rules []rbacv1.PolicyRule) []string {
	var keys []string
	for _, rule := range rules {
		for _, group := range rule.APIGroups {
			for _, resource := range rule.Resources {
				for _, verb := range rule.Verbs {
					keys = append(keys, group+"|"+resource+"|"+verb+"|"+strings.Join(rule.ResourceNames, ","))
				}
			}
		}
	}
	return keys
}

func TestProxyBaseRoleGrantsExactlyTheNeededRules(t *testing.T) {
	got := ruleKeys(proxyBaseRole(t).Rules)
	want := []string{
		"platform.cloudyfolks.io|settings|get|platform.host",
		"iam.cloudyfolks.io|projects|list|",
		// An open connection of an API token with grants is checked again.
		"iam.cloudyfolks.io|projects|get|",
		"iam.cloudyfolks.io|tenants|get|",
		"iam.cloudyfolks.io|serviceaccounts|get|",
		"authorization.k8s.io|subjectaccessreviews|create|",
	}
	want = append(want, ruleKeys(compute.ProxyRules())...)
	want = append(want, ruleKeys(container.ProxyRules())...)
	want = append(want, ruleKeys(database.ProxyRules())...)
	want = append(want, ruleKeys(images.UploadHandlerRules())...)
	for _, key := range got {
		if !slices.Contains(want, key) {
			t.Errorf("the base role grants more than needed: %s", key)
		}
	}
	for _, key := range want {
		if !slices.Contains(got, key) {
			t.Errorf("the base role lacks %s", key)
		}
	}
}
