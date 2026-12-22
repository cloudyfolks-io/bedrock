package database

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/database/engine"
)

func TestTheEngineNetworkPolicySelectsEveryEngineByRole(t *testing.T) {
	policy := EnginesPolicyObject()
	if policy.Spec.PodSelector.MatchLabels[LabelRole] != RoleEngine || len(policy.Spec.PodSelector.MatchLabels) != 1 {
		t.Fatalf("selector %v", policy.Spec.PodSelector.MatchLabels)
	}
	one, err := EnginePolicyObject(databasev1.Database{ObjectMeta: metav1.ObjectMeta{UID: "u1"}})
	must(t, err)
	selector, _, _ := unstructured.NestedStringMap(one.Object, "spec", "podSelector", "matchLabels")
	if selector[LabelRole] != RoleEngine || selector[LabelInstance] != "db-u1" || len(selector) != 2 {
		t.Fatalf("the per-database policy selects %v", selector)
	}
	from, _, _ := unstructured.NestedSlice(one.Object, "spec", "ingress")
	peer := from[0].(map[string]any)["from"].([]any)[0].(map[string]any)["podSelector"].(map[string]any)
	if labels := peer["matchLabels"].(map[string]any); labels[LabelInstance] != "db-u1" || len(labels) != 1 || peer["matchExpressions"] != nil {
		t.Fatalf("peers of one database %v", peer)
	}
	backups := from[0].(map[string]any)["from"].([]any)[1].(map[string]any)["podSelector"].(map[string]any)["matchLabels"].(map[string]any)
	if backups[engine.LabelBackupOf] != "db-u1" || len(backups) != 1 {
		t.Fatalf("the backup jobs of one database are not let in: %v", backups)
	}
}

func TestEveryEngineKindWritesTheRoleLabelOnItsPods(t *testing.T) {
	w := valkeyWorld(t)
	w.reconcile()
	if got := w.valkeyDeployment().Spec.Template.Labels[LabelRole]; got != RoleEngine {
		t.Errorf("engine pods carry role %q", got)
	}
}
