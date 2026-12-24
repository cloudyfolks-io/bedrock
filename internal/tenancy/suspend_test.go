package tenancy

import (
	"context"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

func TestSuspensionReason(t *testing.T) {
	for _, c := range []struct {
		project, tenant bool
		status          metav1.ConditionStatus
		reason          string
	}{
		{false, false, metav1.ConditionFalse, ReasonNotSuspended},
		{true, false, metav1.ConditionTrue, ReasonProjectSuspended},
		{false, true, metav1.ConditionTrue, ReasonTenantSuspended},
		{true, true, metav1.ConditionTrue, ReasonProjectSuspended},
	} {
		project := shopProject()
		project.Spec.Suspended = c.project
		status := ProjectStatus(ProjectObservation{Project: project, TenantSuspended: c.tenant})
		got := meta.FindStatusCondition(status.Conditions, ConditionSuspended)
		if got == nil || got.Status != c.status || got.Reason != c.reason {
			t.Errorf("project %t, tenant %t: %+v", c.project, c.tenant, got)
		}
	}
}

func TestDesiredNamespaceOfASuspendedProject(t *testing.T) {
	if got := DesiredNamespace(shopProject(), false).Labels; got[commonv1.LabelSuspended] != "" {
		t.Errorf("labels = %v", got)
	}
	if got := DesiredNamespace(shopProject(), true).Labels; got[commonv1.LabelSuspended] != "true" {
		t.Errorf("labels = %v", got)
	}
}

func TestOwnerRoleOfASuspendedTenantOnlyReads(t *testing.T) {
	tenant := tenantWith("acme", "10.100.0.0/16")
	tenant.Spec.Suspended = true
	role := OwnerRole(*tenant, []string{"shop"}, []string{"acme"}, []string{"acme-operator"})
	if len(role.Rules) != 4 {
		t.Fatalf("rules = %+v", role.Rules)
	}
	for _, rule := range role.Rules {
		if len(rule.ResourceNames) == 0 || !slices.Equal(rule.Verbs, []string{"get", "list", "watch"}) {
			t.Errorf("rule = %+v", rule)
		}
	}
}

// actingForACustomer is an admin whose requests name a customer.
func actingForACustomer(t *testing.T, cfg *rest.Config) client.Client {
	t.Helper()
	behalf := rest.CopyConfig(cfg)
	behalf.Impersonate = rest.ImpersonationConfig{UserName: "bedrock:root", Groups: []string{"bedrock:bedrock-admins"}, Extra: map[string][]string{iamv1.ExtraOnBehalfOf: {"cust-7"}}}
	acting, err := client.New(behalf, client.Options{Scheme: newScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	return acting
}

// suspensionWorld runs the tenancy controllers with the policies of a release,
// and a project shop with an editor bob and a member carol with a custom role.
func suspensionWorld(t *testing.T) (client.Client, *rest.Config) {
	t.Helper()
	admin, cfg := startEnv(t)
	for _, file := range []string{"10-project-roles.yaml", "20-ownership-policy.yaml", "55-suspended-policy.yaml"} {
		applyFile(t, admin, manifestPath("86-tenancy", file))
	}
	mustCreate(t, admin, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "bedrock-admins"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "Group", Name: "bedrock:bedrock-admins"}},
	})
	startManager(t, cfg, func(mgr ctrl.Manager) error {
		for _, setup := range []func(ctrl.Manager) error{
			(&TenantReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader()}).SetupWithManager,
			(&ProjectReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader()}).SetupWithManager,
			(&RoleReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader()}).SetupWithManager,
		} {
			if err := setup(mgr); err != nil {
				return err
			}
		}
		return nil
	})
	project := projectFor("shop", "acme")
	project.Spec.Members = []iamv1.ProjectMember{member("User", "bob", "editor"), member("User", "carol", "acme-operator")}
	mustCreate(t, admin, tenantWith("acme", "10.100.0.0/16"), roleOf("acme-operator", "acme", policyRule("", "configmaps", "create", "update", "get")), project)
	return admin, cfg
}

func patch(t *testing.T, c client.Client, obj client.Object, body string) error {
	t.Helper()
	return c.Patch(context.Background(), obj, client.RawPatch("application/merge-patch+json", []byte(body)))
}

func configMap(namespace, name string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
}

func execError(t *testing.T, cfg *rest.Config, user, namespace string) error {
	t.Helper()
	as := rest.CopyConfig(cfg)
	as.Impersonate = rest.ImpersonationConfig{UserName: user}
	clientset, err := kubernetes.NewForConfig(as)
	if err != nil {
		t.Fatal(err)
	}
	return clientset.CoreV1().RESTClient().Post().Resource("pods").Namespace(namespace).Name("web").SubResource("exec").
		Param("command", "sh").Param("stdout", "true").Do(context.Background()).Error()
}

func TestSuspendedProjectRefusesTheWritesOfUsers(t *testing.T) {
	admin, cfg := suspensionWorld(t)
	ctx := context.Background()
	alice := actingAs(t, cfg, "bedrock:alice")
	bob := actingAs(t, cfg, "bedrock:bob")
	carol := actingAs(t, cfg, "bedrock:carol")
	runner := actingAs(t, cfg, "bedrock:sa:acme-shop:runner", iamv1.ScopeGroup("acme-shop", "editor"))
	root := actingAs(t, cfg, "bedrock:root", "bedrock:bedrock-admins")
	acting := actingForACustomer(t, cfg)
	controller := actingAs(t, cfg, "system:serviceaccount:kube-system:generic-garbage-collector", "system:masters")

	waitFor(t, func() bool { return bob.Create(ctx, configMap("acme-shop", "kept")) == nil })
	waitFor(t, func() bool { return carol.Create(ctx, configMap("acme-shop", "carols")) == nil })
	waitFor(t, func() bool { return runner.Create(ctx, configMap("acme-shop", "runners")) == nil })
	shop := projectFor("shop", "acme")
	waitFor(t, func() bool {
		return patch(t, alice, shop.DeepCopy(), `{"spec":{"displayName":"Shop"}}`) == nil
	})
	born := projectFor("born", "acme")
	born.Spec.Suspended = true
	eventuallyForbidden(t, denyCreate(admin, alice, born))
	if err := patch(t, alice, shop.DeepCopy(), `{"spec":{"suspended":true}}`); !apierrors.IsForbidden(err) {
		t.Fatalf("an owner suspends: %v", err)
	}

	if err := patch(t, root, shop.DeepCopy(), `{"spec":{"suspended":true}}`); err != nil {
		t.Fatal(err)
	}
	projectReady(t, admin, "shop", hasCondition(ConditionSuspended, metav1.ConditionTrue, ReasonProjectSuspended))
	eventuallyForbidden(t, denyCreate(admin, bob, configMap("acme-shop", "new")))
	kept := configMap("acme-shop", "kept")
	for name, attempt := range map[string]func() error{
		"update":            func() error { return patch(t, bob, kept.DeepCopy(), `{"data":{"a":"b"}}`) },
		"delete":            func() error { return bob.Delete(ctx, kept.DeepCopy()) },
		"delete all":        func() error { return bob.DeleteAllOf(ctx, &corev1.ConfigMap{}, client.InNamespace("acme-shop")) },
		"exec":              func() error { return execError(t, cfg, "bedrock:bob", "acme-shop") },
		"custom role":       denyCreate(admin, carol, configMap("acme-shop", "new")),
		"service account":   denyCreate(admin, runner, configMap("acme-shop", "new")),
		"tenant owner":      denyCreate(admin, alice, configMap("acme-shop", "new")),
		"on behalf":         denyCreate(admin, acting, configMap("acme-shop", "new")),
		"owner resumes":     func() error { return patch(t, alice, shop.DeepCopy(), `{"spec":{"suspended":false}}`) },
		"owner changes":     func() error { return patch(t, alice, shop.DeepCopy(), `{"spec":{"displayName":"x"}}`) },
		"owner deletes":     func() error { return alice.Delete(ctx, shop.DeepCopy()) },
		"on behalf resumes": func() error { return patch(t, acting, shop.DeepCopy(), `{"spec":{"suspended":false}}`) },
	} {
		if err := attempt(); !apierrors.IsForbidden(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, reader := range map[string]client.Client{"editor": bob, "service account": runner} {
		if err := reader.Get(ctx, client.ObjectKeyFromObject(kept), &corev1.ConfigMap{}); err != nil {
			t.Errorf("%s reads: %v", name, err)
		}
	}
	for name, writer := range map[string]client.Client{"admin": root, "controller": controller} {
		if err := writer.Create(ctx, configMap("acme-shop", "by-"+name)); err != nil {
			t.Errorf("%s writes: %v", name, err)
		}
	}

	if err := patch(t, root, shop.DeepCopy(), `{"spec":{"suspended":false}}`); err != nil {
		t.Fatal(err)
	}
	projectReady(t, admin, "shop", hasCondition(ConditionSuspended, metav1.ConditionFalse, ReasonNotSuspended))
	waitFor(t, func() bool { return bob.Create(ctx, configMap("acme-shop", "resumed")) == nil })
	// The exec fails for want of a kubelet, and no longer for the suspension.
	waitFor(t, func() bool { return !apierrors.IsForbidden(execError(t, cfg, "bedrock:bob", "acme-shop")) })
}

func TestSuspendedTenantCoversItsProjectsAndOwners(t *testing.T) {
	admin, cfg := suspensionWorld(t)
	ctx := context.Background()
	alice := actingAs(t, cfg, "bedrock:alice")
	bob := actingAs(t, cfg, "bedrock:bob")
	mustCreate(t, admin, tenantWith("other", "10.104.0.0/16"))
	waitFor(t, func() bool { return bob.Create(ctx, configMap("acme-shop", "kept")) == nil })
	waitFor(t, func() bool { return alice.Create(ctx, projectFor("early", "acme")) == nil })

	if err := patch(t, admin, tenantWith("acme", ""), `{"spec":{"suspended":true}}`); err != nil {
		t.Fatal(err)
	}
	projectReady(t, admin, "shop", hasCondition(ConditionSuspended, metav1.ConditionTrue, ReasonTenantSuspended))
	eventuallyForbidden(t, denyCreate(admin, bob, configMap("acme-shop", "new")))
	eventuallyForbidden(t, denyCreate(admin, alice, projectFor("more", "acme")))
	if err := alice.Delete(ctx, projectFor("early", "acme")); !apierrors.IsForbidden(err) {
		t.Errorf("delete a project of a suspended tenant: %v", err)
	}
	if err := alice.Get(ctx, client.ObjectKey{Name: "early"}, &iamv1.Project{}); err != nil {
		t.Errorf("read a project of a suspended tenant: %v", err)
	}

	// Project early is suspended through its tenant only.
	projectReady(t, admin, "early", hasCondition(ConditionSuspended, metav1.ConditionTrue, ReasonTenantSuspended))
	root := actingAs(t, cfg, "bedrock:root", "bedrock:bedrock-admins")
	acting := actingForACustomer(t, cfg)
	early, network, role := projectFor("early", "acme"), networkFor("acme-kept", "acme"), roleOf("acme-kept", "acme", policyRule("", "configmaps", "get"))
	mustCreate(t, admin, network, role, roleOf("everyone", "", policyRule("", "configmaps", "get")))
	for name, attempt := range map[string]func() error{
		"changes a project": func() error { return patch(t, acting, early.DeepCopy(), `{"spec":{"displayName":"x"}}`) },
		"deletes a project": func() error { return acting.Delete(ctx, early.DeepCopy()) },
		"changes a network": func() error { return patch(t, acting, network.DeepCopy(), `{"spec":{"internetAccess":"Private"}}`) },
		"deletes a network": func() error { return acting.Delete(ctx, network.DeepCopy()) },
		"changes a role":    func() error { return patch(t, acting, role.DeepCopy(), `{"spec":{"description":"x"}}`) },
		"deletes a role":    func() error { return acting.Delete(ctx, role.DeepCopy()) },
		"resumes the tenant": func() error {
			return patch(t, acting, tenantWith("acme", ""), `{"spec":{"suspended":false}}`)
		},
		"changes the tenant": func() error {
			return patch(t, acting, tenantWith("acme", ""), `{"spec":{"displayName":"x"}}`)
		},
		"deletes the tenant": func() error { return acting.Delete(ctx, tenantWith("acme", "")) },
	} {
		if err := attempt(); !apierrors.IsForbidden(err) {
			t.Errorf("on behalf %s: %v", name, err)
		}
	}
	for name, born := range map[string]client.Object{"project": projectFor("born", "acme"), "network": networkFor("acme-born", "acme"), "role": roleOf("acme-born", "acme", policyRule("", "configmaps", "get"))} {
		refused := eventuallyForbidden(t, denyCreate(admin, acting, born))
		if !strings.Contains(refused.Error(), "the tenant is suspended") {
			t.Errorf("on behalf creates a %s: %v", name, refused)
		}
		if err := denyCreate(admin, root, born)(); err != nil {
			t.Errorf("admin creates a %s under a suspended tenant: %v", name, err)
		}
	}
	waitFor(t, func() bool {
		return acting.Create(ctx, projectFor("elsewhere", "other"), client.DryRunAll) == nil
	})
	if err := patch(t, root, early.DeepCopy(), `{"spec":{"displayName":"Early"}}`); err != nil {
		t.Errorf("admin changes a project of a suspended tenant: %v", err)
	}
	if err := patch(t, root, network.DeepCopy(), `{"spec":{"internetAccess":"Private"}}`); err != nil {
		t.Errorf("admin changes a network of a suspended tenant: %v", err)
	}
	if err := patch(t, acting, roleOf("everyone", ""), `{"spec":{"description":"x"}}`); err != nil {
		t.Errorf("on behalf changes a role of no tenant: %v", err)
	}
	if err := patch(t, root, tenantWith("acme", ""), `{"spec":{"displayName":"Acme"}}`); err != nil {
		t.Errorf("admin changes a suspended tenant: %v", err)
	}

	mustCreate(t, admin, projectFor("late", "acme"))
	waitFor(t, func() bool {
		var namespace corev1.Namespace
		return getInto(t, admin, "acme-late", &namespace) && namespace.Labels[commonv1.LabelSuspended] == "true"
	})

	if err := patch(t, root, tenantWith("acme", ""), `{"spec":{"suspended":false}}`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return bob.Create(ctx, configMap("acme-shop", "resumed")) == nil })
	waitFor(t, func() bool { return alice.Create(ctx, projectFor("more", "acme")) == nil })
	if err := patch(t, acting, tenantWith("acme", ""), `{"spec":{"suspended":true}}`); !apierrors.IsForbidden(err) {
		t.Errorf("on behalf suspends the tenant: %v", err)
	}
}
