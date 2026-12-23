package tenancy

import (
	"context"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

func policyRule(group, resource string, verbs ...string) rbacv1.PolicyRule {
	return rbacv1.PolicyRule{APIGroups: []string{group}, Resources: []string{resource}, Verbs: verbs}
}

func roleOf(name, tenant string, rules ...rbacv1.PolicyRule) *iamv1.Role {
	return &iamv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: iamv1.RoleSpec{TenantRef: tenant, Rules: rules}}
}

func startRule() rbacv1.PolicyRule {
	return policyRule("compute.cloudyfolks.io", "virtualmachines/start", "update")
}

func editorRules(t *testing.T) []rbacv1.PolicyRule {
	t.Helper()
	raw, err := os.ReadFile(manifestPath("86-tenancy", "10-project-roles.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for document := range strings.SplitSeq(string(raw), "\n---\n") {
		var role rbacv1.ClusterRole
		if err := yaml.Unmarshal([]byte(document), &role); err != nil {
			t.Fatal(err)
		}
		if role.Name == iamv1.RoleProjectEditor {
			return role.Rules
		}
	}
	t.Fatal("no editor role")
	return nil
}

func TestTheEditorRoleIsTheCeiling(t *testing.T) {
	ceiling := editorRules(t)
	covered := []rbacv1.PolicyRule{
		startRule(),
		policyRule("compute.cloudyfolks.io", "virtualmachines/stop", "update"),
		policyRule("compute.cloudyfolks.io", "virtualmachines", "get", "list", "watch"),
		policyRule("compute.cloudyfolks.io", "virtualmachines/portforward", "get"),
		policyRule("storage.cloudyfolks.io", "fileshares", "get", "list", "watch", "create", "update", "patch", "delete"),
		policyRule("iam.cloudyfolks.io", "serviceaccounts", "get", "list", "watch"),
		{APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{"one"}, Verbs: []string{"get"}},
	}
	if refused := refusedRules(ceiling, covered); len(refused) != 0 {
		t.Errorf("refused %v", refused)
	}
	for name, rule := range map[string]rbacv1.PolicyRule{
		"all verbs":      policyRule("compute.cloudyfolks.io", "virtualmachines", "*"),
		"all resources":  policyRule("compute.cloudyfolks.io", "*", "get"),
		"all groups":     policyRule("*", "virtualmachines", "get"),
		"rolebindings":   policyRule("rbac.authorization.k8s.io", "rolebindings", "create"),
		"nodes":          policyRule("", "nodes", "get"),
		"serviceaccount": policyRule("iam.cloudyfolks.io", "serviceaccounts", "create"),
		"roles":          policyRule("iam.cloudyfolks.io", "roles", "get"),
		"migrate":        policyRule("compute.cloudyfolks.io", "virtualmachines/migrate", "update"),
		"many at once":   policyRule("", "pods", "deletecollection"),
	} {
		if refused := refusedRules(ceiling, []rbacv1.PolicyRule{startRule(), rule}); len(refused) == 0 {
			t.Errorf("%s: not refused", name)
		}
	}
	if refused := refusedRules(nil, []rbacv1.PolicyRule{startRule()}); len(refused) == 0 {
		t.Error("with no ceiling every rule is refused")
	}
}

func customRoleWorld(t *testing.T) client.Client {
	t.Helper()
	c, cfg := startEnv(t)
	applyFile(t, c, manifestPath("86-tenancy", "10-project-roles.yaml"))
	startManager(t, cfg, func(mgr ctrl.Manager) error {
		if err := (&RoleReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader()}).SetupWithManager(mgr); err != nil {
			return err
		}
		return (&ProjectReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader()}).SetupWithManager(mgr)
	})
	return c
}

func roleState(c client.Client, name string, status metav1.ConditionStatus, reason string) bool {
	var role iamv1.Role
	if c.Get(context.Background(), client.ObjectKey{Name: name}, &role) != nil {
		return false
	}
	ready := meta.FindStatusCondition(role.Status.Conditions, commonv1.ConditionReady)
	return ready != nil && ready.Status == status && ready.Reason == reason && ready.ObservedGeneration == role.Generation
}

func clusterRoleNamed(c client.Client, name string) *rbacv1.ClusterRole {
	role := &rbacv1.ClusterRole{}
	if c.Get(context.Background(), client.ObjectKey{Name: name}, role) != nil {
		return nil
	}
	return role
}

func setRules(t *testing.T, c client.Client, obj client.Object, set func()) {
	t.Helper()
	waitFor(t, func() bool {
		if c.Get(context.Background(), client.ObjectKeyFromObject(obj), obj) != nil {
			return false
		}
		set()
		return c.Update(context.Background(), obj) == nil
	})
}

func TestACoveredRoleBecomesAClusterRole(t *testing.T) {
	c := customRoleWorld(t)
	role := roleOf("operator", "", startRule())
	role.Labels = map[string]string{"rbac.authorization.k8s.io/aggregate-to-admin": "true"}
	mustCreate(t, c, role)
	waitFor(t, func() bool { return roleState(c, "operator", metav1.ConditionTrue, ReasonApplied) })
	made := clusterRoleNamed(c, "bedrock:role:operator")
	if made == nil || !reflect.DeepEqual(made.Rules, role.Spec.Rules) || made.AggregationRule != nil {
		t.Fatalf("ClusterRole = %+v", made)
	}
	if want := map[string]string{commonv1.LabelKind: "Role", commonv1.LabelName: "operator"}; !reflect.DeepEqual(made.Labels, want) {
		t.Fatalf("labels = %v", made.Labels)
	}
	if controllerReferenceUID(made.OwnerReferences, "Role") != string(role.UID) {
		t.Fatalf("owners = %v", made.OwnerReferences)
	}
	setRules(t, c, role, func() {
		role.Spec.Rules = []rbacv1.PolicyRule{startRule(), policyRule("", "nodes", "delete")}
	})
	waitFor(t, func() bool {
		return roleState(c, "operator", metav1.ConditionFalse, ReasonRuleNotAllowed) && clusterRoleNamed(c, "bedrock:role:operator") == nil
	})
	var fresh iamv1.Role
	getInto(t, c, "operator", &fresh)
	if message := meta.FindStatusCondition(fresh.Status.Conditions, commonv1.ConditionReady).Message; !strings.Contains(message, "delete nodes") {
		t.Fatalf("message = %q", message)
	}
}

func TestARoleWithTooManyCombinationsIsRefused(t *testing.T) {
	c := customRoleWorld(t)
	repeat := func(value string, n int) []string { return slices.Repeat([]string{value}, n) }
	mustCreate(t, c, roleOf("wide", "", rbacv1.PolicyRule{APIGroups: repeat("compute.cloudyfolks.io", 16), Resources: repeat("virtualmachines", 64), Verbs: repeat("get", 16)}))
	waitFor(t, func() bool { return roleState(c, "wide", metav1.ConditionFalse, ReasonRuleNotAllowed) })
	if clusterRoleNamed(c, "bedrock:role:wide") != nil {
		t.Fatal("a ClusterRole for a refused role")
	}
	var role iamv1.Role
	getInto(t, c, "wide", &role)
	if message := meta.FindStatusCondition(role.Status.Conditions, commonv1.ConditionReady).Message; !strings.Contains(message, "16384 combinations") {
		t.Fatalf("message = %q", message)
	}
	mustCreate(t, c, roleOf("long", "", policyRule("", strings.Repeat("x", 40000), "get")))
	waitFor(t, func() bool { return roleState(c, "long", metav1.ConditionFalse, ReasonRuleNotAllowed) })
}

func TestARoleFollowsTheCeiling(t *testing.T) {
	c := customRoleWorld(t)
	mustCreate(t, c, roleOf("operator", "", startRule()))
	waitFor(t, func() bool { return clusterRoleNamed(c, "bedrock:role:operator") != nil })
	editor := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: iamv1.RoleProjectEditor}}
	var rules []rbacv1.PolicyRule
	setRules(t, c, editor, func() {
		if rules == nil {
			rules = editor.Rules
		}
		editor.Rules = []rbacv1.PolicyRule{policyRule("", "pods", "get")}
	})
	waitFor(t, func() bool {
		return roleState(c, "operator", metav1.ConditionFalse, ReasonRuleNotAllowed) && clusterRoleNamed(c, "bedrock:role:operator") == nil
	})
	setRules(t, c, editor, func() { editor.Rules = rules })
	waitFor(t, func() bool {
		return roleState(c, "operator", metav1.ConditionTrue, ReasonApplied) && clusterRoleNamed(c, "bedrock:role:operator") != nil
	})
}

func TestAMemberHasTheRightsOfTheCustomRoleOnly(t *testing.T) {
	c := customRoleWorld(t)
	project := projectFor("shop", "acme")
	project.Spec.Members = []iamv1.ProjectMember{member("User", "nina", "acme-operator"), member("User", "otto", "other-operator")}
	mustCreate(t, c, tenantWith("acme", "10.100.0.0/16"), project)
	projectReady(t, c, "shop", hasCondition(ConditionAccessReady, metav1.ConditionFalse, ReasonRoleNotFound))
	projectReady(t, c, "shop", hasCondition(commonv1.ConditionDegraded, metav1.ConditionTrue, ReasonRoleNotFound))
	if roleBindingNamed(c, iamv1.RoleProjectEditor) == nil {
		t.Fatal("a missing role stops the other bindings")
	}
	mustCreate(t, c,
		roleOf("acme-operator", "acme", startRule(), policyRule("storage.cloudyfolks.io", "fileshares", "create")),
		roleOf("other-operator", "other", startRule()),
	)
	in := func(group, resource, subresource, verb string) authorizationv1.ResourceAttributes {
		return authorizationv1.ResourceAttributes{Group: group, Resource: resource, Subresource: subresource, Verb: verb, Namespace: "acme-shop"}
	}
	start := in("compute.cloudyfolks.io", "virtualmachines", "start", "update")
	waitFor(t, func() bool { return allowed(t, c, "bedrock:nina", start) })
	waitFor(t, func() bool { return allowed(t, c, "bedrock:nina", in("", "resourcequotas", "", "list")) })
	for name, check := range map[string]struct {
		attributes authorizationv1.ResourceAttributes
		want       bool
	}{
		"fileshares": {in("storage.cloudyfolks.io", "fileshares", "", "create"), true},
		"create":     {in("compute.cloudyfolks.io", "virtualmachines", "", "create"), false},
		"delete":     {in("compute.cloudyfolks.io", "virtualmachines", "", "delete"), false},
		"secrets":    {in("", "secrets", "", "get"), false},
	} {
		if got := allowed(t, c, "bedrock:nina", check.attributes); got != check.want {
			t.Errorf("%s: got %v, want %v", name, got, check.want)
		}
	}
	if allowed(t, c, "bedrock:otto", start) || allowed(t, c, "bedrock:otto", in("", "resourcequotas", "", "list")) {
		t.Error("the role of another tenant gives access")
	}
	projectReady(t, c, "shop", hasCondition(ConditionAccessReady, metav1.ConditionFalse, ReasonRoleNotFound))
	if err := c.Delete(context.Background(), roleOf("acme-operator", "acme")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return roleBindingNamed(c, "bedrock:role:acme-operator") == nil })
	waitFor(t, func() bool { return !allowed(t, c, "bedrock:nina", in("", "resourcequotas", "", "list")) })
}
