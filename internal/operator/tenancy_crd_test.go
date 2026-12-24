package operator

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
)

func validTenant(name string) *iamv1.Tenant {
	return &iamv1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: iamv1.TenantSpec{
			DisplayName: "Acme",
			Owners:      []iamv1.SubjectRef{{Kind: iamv1.SubjectKindUser, Name: "alice"}},
			Quota:       iamv1.TenantQuota{CPU: ptr.To(resource.MustParse("64")), Memory: ptr.To(resource.MustParse("256Gi")), ElasticIPs: ptr.To(int32(4)), Projects: ptr.To(int32(10))},
			Network:     iamv1.TenantNetworkSpec{VPCCIDR: "10.100.0.0/16"},
		},
	}
}

func TestTenantValidation(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()

	tenant := validTenant("acme")
	createValid(t, c, tenant)

	tenant.Status.VPC = "t-acme"
	tenant.Status.Usage.ElasticIPs = ptr.To(int32(1))
	if err := c.Status().Update(ctx, tenant); err != nil {
		t.Fatalf("status must be writable through the status subresource: %v", err)
	}

	tenant.Spec.Network.VPCCIDR = "10.200.0.0/16"
	updateInvalid(t, c, tenant, "vpcCIDR is immutable")

	badCIDR := validTenant("bad-cidr")
	badCIDR.Spec.Network.VPCCIDR = "not-a-cidr"
	createInvalid(t, c, badCIDR, "vpcCIDR must be a CIDR")

	badOwner := validTenant("bad-owner")
	badOwner.Spec.Owners = []iamv1.SubjectRef{{Kind: "Robot", Name: "r2"}}
	createInvalid(t, c, badOwner, "Unsupported value")

	tokenOwner := validTenant("token-owner")
	tokenOwner.Spec.Owners = []iamv1.SubjectRef{{Kind: iamv1.SubjectKindUser, Name: "token:0d9c1f9e"}}
	createInvalid(t, c, tokenOwner, "a user name does not start with token:")

	createInvalid(t, c, validTenant("Acme"), "the name must be lowercase letters and digits only")
	createInvalid(t, c, validTenant(strings.Repeat("a", 31)), "the name must have at most 30 characters")
	createValid(t, c, validTenant(strings.Repeat("a", 30)))
}

func TestProjectValidation(t *testing.T) {
	c, _ := StartTestEnv(t)

	project := &iamv1.Project{
		ObjectMeta: metav1.ObjectMeta{Name: "shop"},
		Spec: iamv1.ProjectSpec{
			TenantRef: "acme",
			Members:   []iamv1.ProjectMember{{Ref: iamv1.SubjectRef{Kind: iamv1.SubjectKindGroup, Name: "devs"}, Role: iamv1.MemberRoleEditor}},
			Quota:     iamv1.ProjectQuota{CPU: ptr.To(resource.MustParse("8")), VMs: ptr.To(int32(5)), Containers: ptr.To(int32(12)), KubernetesClusters: ptr.To(int32(3)), Registries: ptr.To(int32(3))},
		},
	}
	createValid(t, c, project)

	project.Status.Namespace = iamv1.ProjectNamespace("acme", "shop")
	if err := c.Status().Update(context.Background(), project); err != nil {
		t.Fatalf("status must be writable through the status subresource: %v", err)
	}

	project.Spec.TenantRef = "other"
	updateInvalid(t, c, project, "tenantRef is immutable")

	badRole := &iamv1.Project{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-role"},
		Spec: iamv1.ProjectSpec{
			TenantRef: "acme",
			Members:   []iamv1.ProjectMember{{Ref: iamv1.SubjectRef{Kind: iamv1.SubjectKindUser, Name: "bob"}, Role: "Admin"}},
		},
	}
	createInvalid(t, c, badRole, "spec.members[0].role")

	member := func(name, kind, subject string) *iamv1.Project {
		return &iamv1.Project{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: iamv1.ProjectSpec{
			TenantRef: "acme",
			Members:   []iamv1.ProjectMember{{Ref: iamv1.SubjectRef{Kind: kind, Name: subject}, Role: iamv1.MemberRoleEditor}},
		}}
	}
	createInvalid(t, c, member("by-token", iamv1.SubjectKindUser, "token:0d9c1f9e"), "a user name does not start with token:")
	createInvalid(t, c, member("by-scope", iamv1.SubjectKindGroup, "scope:acme-shop:viewer"), "a group does not start with scope:")
	createValid(t, c, member("by-account", iamv1.SubjectKindUser, "sa:bedrock-system:ci"))

	negative := &iamv1.Project{ObjectMeta: metav1.ObjectMeta{Name: "negative"}, Spec: iamv1.ProjectSpec{TenantRef: "acme", Quota: iamv1.ProjectQuota{Registries: ptr.To(int32(-1))}}}
	createInvalid(t, c, negative, "registries")

	badTenantRef := &iamv1.Project{ObjectMeta: metav1.ObjectMeta{Name: "bad-ref"}, Spec: iamv1.ProjectSpec{TenantRef: strings.Repeat("a", 31)}}
	createInvalid(t, c, badTenantRef, "spec.tenantRef")

	longName := &iamv1.Project{ObjectMeta: metav1.ObjectMeta{Name: strings.Repeat("p", 31)}, Spec: iamv1.ProjectSpec{TenantRef: "acme"}}
	createInvalid(t, c, longName, "the name must have at most 30 characters")
}

func customRole(name, tenant string, rules ...rbacv1.PolicyRule) *iamv1.Role {
	if len(rules) == 0 {
		rules = []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get"}}}
	}
	return &iamv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: iamv1.RoleSpec{TenantRef: tenant, Rules: rules}}
}

func TestRoleValidation(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()

	global := customRole("auditor", "")
	createValid(t, c, global)
	tenant := customRole("acme-operator", "acme")
	createValid(t, c, tenant)

	for _, reserved := range []string{"owner", "editor", "viewer", "member"} {
		createInvalid(t, c, customRole(reserved, ""), "is a built-in role")
	}
	createInvalid(t, c, customRole("with.dot", ""), "the name must be a DNS label")
	createInvalid(t, c, customRole("operator", "acme"), "must start with the tenant name and a hyphen")
	createInvalid(t, c, customRole("acmex-operator", "acme"), "must start with the tenant name and a hyphen")
	createInvalid(t, c, &iamv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "no-rules"}}, "spec.rules")
	createInvalid(t, c, customRole("urls", "", rbacv1.PolicyRule{NonResourceURLs: []string{"/metrics"}, Verbs: []string{"get"}}), "a rule names apiGroups, resources and verbs")
	createInvalid(t, c, customRole("mixed", "", rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"pods"}, NonResourceURLs: []string{"/metrics"}, Verbs: []string{"get"}}), "a rule has no nonResourceURLs")
	createInvalid(t, c, customRole("noverbs", "", rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{}}), "a rule names apiGroups, resources and verbs")

	names := func(n int) []string { return slices.Repeat([]string{"a"}, n) }
	widest := rbacv1.PolicyRule{APIGroups: names(16), Resources: names(64), Verbs: names(16), ResourceNames: names(64)}
	createValid(t, c, customRole("widest", "", widest))
	for name, widen := range map[string]func(*rbacv1.PolicyRule){
		"groups":    func(r *rbacv1.PolicyRule) { r.APIGroups = names(17) },
		"resources": func(r *rbacv1.PolicyRule) { r.Resources = names(65) },
		"verbs":     func(r *rbacv1.PolicyRule) { r.Verbs = names(17) },
		"names":     func(r *rbacv1.PolicyRule) { r.ResourceNames = names(65) },
	} {
		wide := *widest.DeepCopy()
		widen(&wide)
		createInvalid(t, c, customRole("wide-"+name, "", wide), "a rule has at most 16 apiGroups")
	}

	moved := tenant.DeepCopy()
	moved.Spec.TenantRef = ""
	updateInvalid(t, c, moved, "tenantRef is immutable")
	claimed := global.DeepCopy()
	claimed.Spec.TenantRef = "auditor"
	updateInvalid(t, c, claimed, "tenantRef")

	edited := tenant.DeepCopy()
	edited.Spec.Description = "Starts and stops VMs"
	if err := c.Update(ctx, edited); err != nil {
		t.Fatalf("the description and the rules can change: %v", err)
	}
}

func TestNetworkValidation(t *testing.T) {
	c, _ := StartTestEnv(t)

	network := &networkv1.Network{
		ObjectMeta: metav1.ObjectMeta{Name: iamv1.DefaultNetworkName("acme")},
		Spec:       networkv1.NetworkSpec{TenantRef: "acme", CIDR: "10.100.0.0/16", EnableExternal: true},
	}
	createValid(t, c, network)

	network.Status.VPC = "t-acme"
	if err := c.Status().Update(context.Background(), network); err != nil {
		t.Fatalf("status must be writable through the status subresource: %v", err)
	}

	network.Spec.CIDR = "10.101.0.0/16"
	updateInvalid(t, c, network, "cidr is immutable")

	var fresh networkv1.Network
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(network), &fresh); err != nil {
		t.Fatal(err)
	}
	fresh.Spec.TenantRef = "other"
	updateInvalid(t, c, &fresh, "tenantRef is immutable")

	createInvalid(t, c, &networkv1.Network{ObjectMeta: metav1.ObjectMeta{Name: "bad"}, Spec: networkv1.NetworkSpec{TenantRef: "acme", CIDR: "10.0.0.0"}}, "cidr must be a CIDR")
}

func networkWith(name string, spec networkv1.NetworkSpec) *networkv1.Network {
	spec.TenantRef = "acme"
	return &networkv1.Network{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: spec}
}

func TestNetworkRangesValidation(t *testing.T) {
	c, _ := StartTestEnv(t)
	createValid(t, c, networkWith("ranges-old", networkv1.NetworkSpec{CIDR: "10.100.0.0/16"}))
	createValid(t, c, networkWith("ranges-several", networkv1.NetworkSpec{CIDRs: []string{"10.0.0.0/16", "172.16.0.0/16", "192.168.0.0/24"}}))
	createValid(t, c, networkWith("ranges-wide", networkv1.NetworkSpec{CIDRs: []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"}}))

	createInvalid(t, c, networkWith("ranges-both", networkv1.NetworkSpec{CIDR: "10.100.0.0/16", CIDRs: []string{"10.100.0.0/16"}}), "set exactly one of cidr and cidrs")
	createInvalid(t, c, networkWith("ranges-none", networkv1.NetworkSpec{}), "set exactly one of cidr and cidrs")
	createInvalid(t, c, networkWith("ranges-nested", networkv1.NetworkSpec{CIDRs: []string{"10.0.0.0/16", "10.0.1.0/24"}}), "the cidrs must not overlap each other")
	createInvalid(t, c, networkWith("ranges-nested-first", networkv1.NetworkSpec{CIDRs: []string{"10.0.1.0/24", "10.0.0.0/16"}}), "the cidrs must not overlap each other")
	createInvalid(t, c, networkWith("ranges-twice", networkv1.NetworkSpec{CIDRs: []string{"10.0.0.0/16", "10.0.0.0/16"}}), "Duplicate value")
	createInvalid(t, c, networkWith("ranges-host-bits", networkv1.NetworkSpec{CIDRs: []string{"10.0.0.5/16"}}), "every cidrs entry must be a canonical IPv4 network")
	createInvalid(t, c, networkWith("ranges-ipv6", networkv1.NetworkSpec{CIDRs: []string{"fd00::/64"}}), "every cidrs entry must be a canonical IPv4 network")
	createInvalid(t, c, networkWith("ranges-text", networkv1.NetworkSpec{CIDRs: []string{"nonsense"}}), "every cidrs entry must be a canonical IPv4 network")

	many := make([]string, 9)
	for i := range many {
		many[i] = fmt.Sprintf("10.%d.0.0/16", i)
	}
	createInvalid(t, c, networkWith("ranges-many", networkv1.NetworkSpec{CIDRs: many}), "must have at most 8 items")
}

func TestNetworkRangesMigration(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	old := networkWith("migrate-old", networkv1.NetworkSpec{CIDR: "10.100.0.0/16"})
	createValid(t, c, old)

	keepBoth := old.DeepCopy()
	keepBoth.Spec.CIDRs = []string{"10.100.0.0/16"}
	updateInvalid(t, c, keepBoth, "set exactly one of cidr and cidrs")

	drop := old.DeepCopy()
	drop.Spec.CIDR = ""
	drop.Spec.CIDRs = []string{"172.16.0.0/16"}
	updateInvalid(t, c, drop, "cidr can only be replaced by a cidrs list that holds it")

	change := old.DeepCopy()
	change.Spec.CIDR = "10.101.0.0/16"
	updateInvalid(t, c, change, "cidr is immutable")

	touched := old.DeepCopy()
	touched.Labels = map[string]string{"touched": "yes"}
	touched.Spec.EnableExternal = true
	if err := c.Update(ctx, touched); err != nil {
		t.Fatalf("an update of another field of an old Network must be accepted: %v", err)
	}
	old = touched

	migrated := old.DeepCopy()
	migrated.Spec.CIDR = ""
	migrated.Spec.CIDRs = []string{"10.100.0.0/16", "172.16.0.0/16"}
	if err := c.Update(ctx, migrated); err != nil {
		t.Fatalf("replacing cidr by a list that holds it must be accepted: %v", err)
	}

	grown := migrated.DeepCopy()
	grown.Spec.CIDRs = append(grown.Spec.CIDRs, "192.168.0.0/24")
	if err := c.Update(ctx, grown); err != nil {
		t.Fatalf("adding a range must be accepted: %v", err)
	}

	shrunk := grown.DeepCopy()
	shrunk.Spec.CIDRs = []string{"10.100.0.0/16", "192.168.0.0/24"}
	updateInvalid(t, c, shrunk, "cidrs can only be added to")

	overlapping := grown.DeepCopy()
	overlapping.Spec.CIDRs = append(overlapping.Spec.CIDRs, "172.16.4.0/24")
	updateInvalid(t, c, overlapping, "the cidrs must not overlap each other")

	back := grown.DeepCopy()
	back.Spec.CIDRs = nil
	back.Spec.CIDR = "10.100.0.0/16"
	updateInvalid(t, c, back, "cidrs can only be added to")
}

func TestNetworkVrfIDValidation(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	for _, id := range []int32{1, 7, 252, 256, 1000, 60001, 65535} {
		createValid(t, c, networkWith(fmt.Sprintf("vrf-ok-%d", id), networkv1.NetworkSpec{CIDR: "10.100.0.0/16", VrfID: ptr.To(id)}))
	}
	for _, id := range []int32{0, -1, 65536} {
		createInvalid(t, c, networkWith(fmt.Sprintf("vrf-range-%d", id+1), networkv1.NetworkSpec{CIDR: "10.100.0.0/16", VrfID: ptr.To(id)}), "vrfId")
	}
	for _, id := range []int32{253, 254, 255} {
		createInvalid(t, c, networkWith(fmt.Sprintf("vrf-host-%d", id), networkv1.NetworkSpec{CIDR: "10.100.0.0/16", VrfID: ptr.To(id)}), "vrfId must not be a host routing table")
	}

	pinned := networkWith("vrf-pinned", networkv1.NetworkSpec{CIDR: "10.100.0.0/16", VrfID: ptr.To(int32(1500))})
	createValid(t, c, pinned)

	changed := pinned.DeepCopy()
	changed.Spec.VrfID = ptr.To(int32(1501))
	updateInvalid(t, c, changed, "vrfId is immutable once set")

	cleared := pinned.DeepCopy()
	cleared.Spec.VrfID = nil
	updateInvalid(t, c, cleared, "vrfId is immutable once set")

	touched := pinned.DeepCopy()
	touched.Spec.EnableExternal = true
	if err := c.Update(ctx, touched); err != nil {
		t.Fatalf("an update of another field must be accepted: %v", err)
	}

	free := networkWith("vrf-later", networkv1.NetworkSpec{CIDR: "10.100.0.0/16"})
	createValid(t, c, free)
	free.Spec.VrfID = ptr.To(int32(1600))
	updateInvalid(t, c, free, "vrfId can only be set when the Network is created")
}

func TestTenantVrfIDValidation(t *testing.T) {
	c, _ := StartTestEnv(t)
	for _, id := range []int32{0, 253, 255, 65536} {
		bad := validTenant(fmt.Sprintf("vrf%d", id))
		bad.Spec.Network.VrfID = ptr.To(id)
		createInvalid(t, c, bad, "vrfId")
	}
	tenant := validTenant("vrfok")
	tenant.Spec.Network.VrfID = ptr.To(int32(1500))
	createValid(t, c, tenant)
	changed := tenant.DeepCopy()
	changed.Spec.Network.VrfID = ptr.To(int32(1501))
	updateInvalid(t, c, changed, "vrfId is immutable once set")
	cleared := tenant.DeepCopy()
	cleared.Spec.Network.VrfID = nil
	updateInvalid(t, c, cleared, "vrfId is immutable once set")
	late := validTenant("vrflate")
	createValid(t, c, late)
	late.Spec.Network.VrfID = ptr.To(int32(1600))
	updateInvalid(t, c, late, "vrfId can only be set when the Tenant is created")
}
