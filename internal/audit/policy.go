package audit

import (
	"fmt"
	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"

	auditpolicy "k8s.io/apiserver/pkg/audit/policy"
	sigyaml "sigs.k8s.io/yaml"
)

var readVerbs = []string{"get", "list", "watch"}

var writeVerbs = []string{"create", "update", "patch", "delete", "deletecollection"}

var secretBearingKinds = []string{"apitokens", "authcodes", "authrequests", "credentials", "devicerequests", "refreshtokens", "sessions", "signingkeys"}

func Policy(readLevel string) ([]byte, error) {
	if readLevel != "Metadata" && readLevel != "RequestResponse" {
		return nil, fmt.Errorf("audit level %q is not Metadata or RequestResponse", readLevel)
	}
	policy := map[string]any{
		"apiVersion": "audit.k8s.io/v1",
		"kind":       "Policy",
		"omitStages": []string{"RequestReceived"},
		"rules":      rules(readLevel),
	}
	return sigyaml.Marshal(policy)
}

func rules(readLevel string) []map[string]any {
	return []map[string]any{
		{"level": "None", "nonResourceURLs": []string{"/healthz*", "/livez*", "/readyz*", "/version", "/metrics"}},
		{"level": "None", "resources": []map[string]any{
			{"group": "", "resources": []string{"events"}},
			{"group": "coordination.k8s.io", "resources": []string{"leases"}},
		}},
		{"level": "None", "userGroups": []string{"system:nodes"}, "verbs": readVerbs},
		{"level": "Metadata", "resources": []map[string]any{
			{"group": "", "resources": []string{"secrets", "configmaps", "serviceaccounts/token"}},
			{"group": "authentication.k8s.io", "resources": []string{"tokenreviews"}},
			{"group": iamv1.GroupVersion.Group, "resources": secretBearingKinds},
		}},
		{"level": "Metadata", "resources": bedrockResources("*/status")},
		{"level": "Metadata", "resources": []map[string]any{{"group": platformv1.GroupVersion.Group, "resources": []string{"settings", "settings/status"}}}},
		{"level": "RequestResponse", "resources": bedrockResources(), "verbs": writeVerbs},
		{"level": readLevel, "verbs": readVerbs},
		{"level": "Metadata"},
	}
}

// bedrockResources matches the resources in every group of Bedrock, all of them
// when none is named.
func bedrockResources(resources ...string) []map[string]any {
	var out []map[string]any
	for _, group := range bedrockapi.Groups() {
		entry := map[string]any{"group": group}
		if len(resources) > 0 {
			entry["resources"] = resources
		}
		out = append(out, entry)
	}
	return out
}

func Validate(policy []byte) error {
	_, err := auditpolicy.LoadPolicyFromBytes(policy)
	return err
}
