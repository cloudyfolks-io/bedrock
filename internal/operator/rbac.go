package operator

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	sigyaml "sigs.k8s.io/yaml"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const leaderRoleName = "bedrock-operator-leader"

func OperatorRole(bundle release.Bundle) (rbacv1.ClusterRole, error) {
	// The operator applies the objects of every version of every addon.
	objects := slices.Concat(releaseObjects(bundle), addonObjects(bundle))
	addonKinds, err := renderedAddonKinds(bundle)
	if err != nil {
		return rbacv1.ClusterRole{}, err
	}
	plurals := crdPlurals(objects)
	var rules []rbacv1.PolicyRule
	for _, kind := range groupKinds(append(objectKinds(objects), addonKinds...)) {
		rules = append(rules, rbacv1.PolicyRule{APIGroups: []string{kind.Group}, Resources: []string{resourceOf(kind, plurals)}, Verbs: verbsFor(kind)})
	}
	return rbacv1.ClusterRole{
		TypeMeta:   metav1.TypeMeta{APIVersion: rbacv1.SchemeGroupVersion.String(), Kind: "ClusterRole"},
		ObjectMeta: metav1.ObjectMeta{Name: operatorDeployment, Labels: map[string]string{release.ComponentLabel: "bedrock"}},
		Rules:      mergeRules(slices.Concat(rules, fixedRules(), areaRules(), oldImagesRules(bundle))),
	}, nil
}

func ensureOperatorRole(ctx context.Context, c client.Client, bundle release.Bundle) error {
	role, err := OperatorRole(bundle)
	if err != nil {
		return err
	}
	leader, binding := leaderElectionAccess()
	for _, obj := range []runtime.Object{&leader, &binding, &role} {
		if err := ssa.Apply(ctx, c, obj, platformv1.OperatorFieldManager); err != nil {
			return err
		}
	}
	return nil
}

func leaderElectionAccess() (rbacv1.Role, rbacv1.RoleBinding) {
	meta := metav1.ObjectMeta{Name: leaderRoleName, Namespace: release.SystemNamespace, Labels: map[string]string{release.ComponentLabel: "bedrock"}}
	role := rbacv1.Role{
		TypeMeta:   metav1.TypeMeta{APIVersion: rbacv1.SchemeGroupVersion.String(), Kind: "Role"},
		ObjectMeta: meta,
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"coordination.k8s.io"}, Resources: []string{"leases"}, Verbs: standardVerbs()},
			// The fencing controller watches the BMC Secrets of the Hosts.
			{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"list", "watch"}},
		},
	}
	binding := rbacv1.RoleBinding{
		TypeMeta:   metav1.TypeMeta{APIVersion: rbacv1.SchemeGroupVersion.String(), Kind: "RoleBinding"},
		ObjectMeta: meta,
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: leaderRoleName},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: operatorDeployment, Namespace: release.SystemNamespace}},
	}
	return role, binding
}

func RoleYAML(role rbacv1.ClusterRole) ([]byte, error) {
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&role)
	if err != nil {
		return nil, err
	}
	unstructured.RemoveNestedField(content, "metadata", "creationTimestamp")
	return sigyaml.Marshal(content)
}

func standardVerbs() []string {
	return []string{"create", "delete", "get", "list", "patch", "update", "watch"}
}

func verbsFor(kind schema.GroupKind) []string {
	if neverDeleted(kind) {
		return standardVerbsWithoutDelete()
	}
	if appliedOnly(kind) {
		return appliedVerbs()
	}
	return standardVerbs()
}

func appliedOnly(kind schema.GroupKind) bool {
	return slices.Contains([]schema.GroupKind{
		{Kind: "Secret"},
		{Group: "storage.k8s.io", Kind: "StorageClass"},
		{Group: "snapshot.storage.k8s.io", Kind: "VolumeSnapshotClass"},
	}, kind)
}

func appliedVerbs() []string {
	return []string{"create", "delete", "get", "patch"}
}

func neverDeleted(kind schema.GroupKind) bool {
	return kind == (schema.GroupKind{Kind: "Namespace"}) || kind == (schema.GroupKind{Group: "apiextensions.k8s.io", Kind: "CustomResourceDefinition"})
}

func standardVerbsWithoutDelete() []string {
	return []string{"create", "get", "list", "patch", "update", "watch"}
}

func fixedRules() []rbacv1.PolicyRule {
	read := []string{"get", "list", "watch"}
	return []rbacv1.PolicyRule{
		{APIGroups: []string{platformv1.GroupVersion.Group}, Resources: []string{
			"addons", "addons/status",
			"clusterconfigs",
			"clusters", "clusters/status",
			"hosts", "hosts/status",
			"settings", "settings/status",
		}, Verbs: standardVerbs()},
		{APIGroups: []string{iamv1.GroupVersion.Group}, Resources: []string{
			"apitokens", "apitokens/status",
			"authcodes", "authcodes/status",
			"authrequests", "authrequests/status",
			"credentials", "credentials/status",
			"devicerequests", "devicerequests/status",
			"factorproviders",
			"groups", "groups/status",
			"identityproviders", "identityproviders/status",
			"oauthclients", "oauthclients/status",
			"projects", "projects/status",
			"refreshtokens", "refreshtokens/status",
			"roles", "roles/status",
			"serviceaccounts", "serviceaccounts/status",
			"sessions", "sessions/status",
			"signingkeys", "signingkeys/status",
			"tenants", "tenants/status",
			"users", "users/status",
		}, Verbs: standardVerbs()},
		{APIGroups: []string{computev1.GroupVersion.Group}, Resources: []string{
			"buildconfigs",
			"builds", "builds/status",
			"clusterimages", "clusterimages/status",
			"containers", "containers/status",
			"images", "images/status",
			"kubernetesclusters", "kubernetesclusters/status",
			"sshkeys", "sshkeys/status",
			"virtualmachines", "virtualmachines/status",
		}, Verbs: standardVerbs()},
		{APIGroups: []string{networkv1.GroupVersion.Group}, Resources: []string{
			"dnszones", "dnszones/status",
			"elasticips", "elasticips/status",
			"internetgateways", "internetgateways/status",
			"loadbalancers", "loadbalancers/status",
			"networkpeerings", "networkpeerings/status",
			"networks", "networks/status",
			"securitygroups", "securitygroups/status",
			"subnets", "subnets/status",
		}, Verbs: standardVerbs()},
		{APIGroups: []string{storagev1.GroupVersion.Group}, Resources: []string{
			"buckets", "buckets/status",
			"bucketusers", "bucketusers/status",
			"fileshares", "fileshares/status",
			"virtualmachinebackups", "virtualmachinebackups/status",
			"virtualmachinerestores", "virtualmachinerestores/status",
			"volumes", "volumes/status",
			"volumesnapshots", "volumesnapshots/status",
			"volumetypes", "volumetypes/status",
		}, Verbs: standardVerbs()},
		{APIGroups: []string{databasev1.GroupVersion.Group}, Resources: []string{
			"databaseclasses",
			"databases", "databases/status",
			"databaseschemas", "databaseschemas/status",
			"databaseusers", "databaseusers/status",
			"databaseversions",
		}, Verbs: standardVerbs()},
		{APIGroups: []string{registryv1.GroupVersion.Group}, Resources: []string{
			"registries", "registries/status",
			"registrycredentials", "registrycredentials/status",
			"registrymirrors", "registrymirrors/status",
		}, Verbs: standardVerbs()},
		{APIGroups: []string{""}, Resources: []string{"nodes"}, Verbs: []string{"get", "list", "patch", "update", "watch"}},
		{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"delete", "get", "list", "watch"}},
		{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"list", "update"}},
		{APIGroups: []string{""}, Resources: []string{"pods/eviction"}, Verbs: []string{"create"}},
		{APIGroups: []string{""}, Resources: []string{"pods/exec"}, Verbs: []string{"create", "get"}},
		{APIGroups: []string{""}, Resources: []string{"events"}, Verbs: []string{"create", "patch"}},
		{APIGroups: []string{"coordination.k8s.io"}, Resources: []string{"leases"}, Verbs: read},
		{APIGroups: []string{"storage.k8s.io"}, Resources: []string{"volumeattachments"}, Verbs: []string{"delete", "list"}},
		// A VolumeType has its own StorageClass and stays while a volume uses it.
		{APIGroups: []string{"storage.k8s.io"}, Resources: []string{"storageclasses"}, Verbs: []string{"create", "delete", "get", "list", "patch", "watch"}},
		{APIGroups: []string{""}, Resources: []string{"persistentvolumes"}, Verbs: read},
		// The KubernetesCluster controller keeps a PodDisruptionBudget per
		// highly available control plane and per etcd of one.
		{APIGroups: []string{"policy"}, Resources: []string{"poddisruptionbudgets"}, Verbs: []string{"create", "delete", "get", "patch"}},
		{APIGroups: []string{"apps"}, Resources: []string{"controllerrevisions"}, Verbs: read},
		{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"get", "patch"}},
		{APIGroups: []string{"k0s.k0sproject.io"}, Resources: []string{"clusterconfigs"}, Verbs: []string{"get", "patch"}},
		{APIGroups: []string{vmGVK.Group}, Resources: []string{"virtualmachineinstances"}, Verbs: []string{"get", "list"}},
		{APIGroups: []string{vmGVK.Group}, Resources: []string{"virtualmachines"}, Verbs: []string{"create", "delete", "get", "list", "patch"}},
		// The maintenance of a host live-migrates its VMs, and stops the
		// migrations again when the maintenance is cancelled.
		{APIGroups: []string{vmGVK.Group}, Resources: []string{"virtualmachineinstancemigrations"}, Verbs: []string{"create", "delete", "list", "watch"}},
		{APIGroups: []string{rbacv1.GroupName}, Resources: []string{"clusterrolebindings", "clusterroles", "rolebindings", "roles"}, Verbs: []string{"bind", "escalate"}},
		{APIGroups: []string{rbacv1.GroupName}, Resources: []string{"clusterroles"}, Verbs: []string{"patch"}},
	}
}

func releaseObjects(bundle release.Bundle) []*unstructured.Unstructured {
	var objects []*unstructured.Unstructured
	for _, group := range bundle.Groups {
		objects = append(objects, group.Objects...)
	}
	return objects
}

func objectKinds(objects []*unstructured.Unstructured) []schema.GroupVersionKind {
	kinds := make([]schema.GroupVersionKind, 0, len(objects))
	for _, obj := range objects {
		kinds = append(kinds, obj.GroupVersionKind())
	}
	return kinds
}

func renderedAddonKinds(bundle release.Bundle) ([]schema.GroupVersionKind, error) {
	var kinds []schema.GroupVersionKind
	for _, input := range sampleAddonInputs(bundle) {
		for _, addon := range DefaultAddons() {
			rendered, err := addon.Render(input)
			if err != nil {
				return nil, fmt.Errorf("%s addon: %w", addon.Name, err)
			}
			kinds = append(kinds, objectKinds(slices.Concat(rendered.Objects, rendered.Absent))...)
			for _, probe := range rendered.Probes {
				kinds = append(kinds, probe.GVK)
			}
		}
	}
	return kinds, nil
}

func sampleAddonInputs(bundle release.Bundle) []AddonInput {
	cluster := platformv1.Cluster{Spec: platformv1.ClusterSpec{API: platformv1.APISpec{VIP: "10.0.0.10"}}}
	hosts := []platformv1.Host{{
		ObjectMeta: metav1.ObjectMeta{Name: "sample"},
		Spec:       platformv1.HostSpec{Roles: []string{platformv1.RoleCephOSD}, Storage: platformv1.HostStorageSpec{Devices: []string{"/dev/sample"}}},
		Status:     platformv1.HostStatus{Storage: &platformv1.HostStorageStatus{Devices: []platformv1.DeviceProbe{{Path: "/dev/sample", Block: true}}}},
	}}
	secret := &corev1.Secret{Data: map[string][]byte{"tls.crt": []byte("crt"), "tls.key": []byte("key")}}
	ca := &corev1.Secret{Data: map[string][]byte{"ca.crt": []byte("ca"), "tls.crt": []byte("ca"), "tls.key": []byte("key")}}
	letsEncrypt := withSettings(sampleSettings(), map[string]string{"platform.tls-mode": "LetsEncrypt", "letsencrypt.email": "ops@example.com"})
	custom := withSettings(sampleSettings(), map[string]string{"platform.tls-mode": "Custom", "platform.custom-tls": "sample"})
	// Any image: the kinds of the rendered objects do not depend on it.
	const ceph = "sample"
	return []AddonInput{
		{CephImage: ceph, Cluster: cluster, Hosts: hosts, Settings: sampleSettings(), Bundle: bundle, PlatformCA: ca, WebhookToken: "sample", AuthnInstalled: true},
		{Cluster: cluster, Hosts: hosts, Settings: letsEncrypt, Bundle: bundle, PlatformCA: ca, WebhookToken: "sample", AuthnInstalled: true},
		{Cluster: cluster, Hosts: hosts, Settings: custom, Bundle: bundle, CustomTLS: secret, PlatformCA: ca, WebhookToken: "sample", AuthnInstalled: true},
	}
}

func sampleSettings() map[string]string {
	values := map[string]string{}
	for _, def := range settings.Catalog() {
		values[def.Key] = def.Default
	}
	values["platform.host"] = "sample.example.test"
	return values
}

func withSettings(base, overrides map[string]string) map[string]string {
	merged := maps.Clone(base)
	maps.Copy(merged, overrides)
	return merged
}

func crdPlurals(objects []*unstructured.Unstructured) map[schema.GroupKind]string {
	plurals := map[schema.GroupKind]string{}
	for _, obj := range objects {
		if obj.GetKind() != "CustomResourceDefinition" {
			continue
		}
		group, _, _ := unstructured.NestedString(obj.Object, "spec", "group")
		kind, _, _ := unstructured.NestedString(obj.Object, "spec", "names", "kind")
		plural, _, _ := unstructured.NestedString(obj.Object, "spec", "names", "plural")
		plurals[schema.GroupKind{Group: group, Kind: kind}] = plural
	}
	return plurals
}

func groupKinds(kinds []schema.GroupVersionKind) []schema.GroupKind {
	var unique []schema.GroupKind
	for _, kind := range kinds {
		if groupKind := kind.GroupKind(); groupKind.Kind != "" && !slices.Contains(unique, groupKind) {
			unique = append(unique, groupKind)
		}
	}
	return unique
}

func resourceOf(kind schema.GroupKind, plurals map[schema.GroupKind]string) string {
	if plural, ok := plurals[kind]; ok {
		return plural
	}
	resource, _ := meta.UnsafeGuessKindToResource(kind.WithVersion(""))
	return resource.Resource
}

func mergeRules(rules []rbacv1.PolicyRule) []rbacv1.PolicyRule {
	resources := map[string][]string{}
	keys := map[string]rbacv1.PolicyRule{}
	var named []rbacv1.PolicyRule
	for _, rule := range rules {
		if len(rule.ResourceNames) > 0 {
			// A rule for named objects stays apart: merged, it would grant
			// its verbs on every object of the resource.
			copied := *rule.DeepCopy()
			copied.Verbs = slices.Sorted(slices.Values(copied.Verbs))
			named = append(named, copied)
			continue
		}
		verbs := slices.Sorted(slices.Values(rule.Verbs))
		for _, group := range rule.APIGroups {
			key := group + "|" + strings.Join(verbs, ",")
			keys[key] = rbacv1.PolicyRule{APIGroups: []string{group}, Verbs: verbs}
			for _, resource := range rule.Resources {
				if !slices.Contains(resources[key], resource) {
					resources[key] = append(resources[key], resource)
				}
			}
		}
	}
	merged := make([]rbacv1.PolicyRule, 0, len(keys))
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		if len(resources[key]) == 0 {
			continue
		}
		rule := keys[key]
		rule.Resources = slices.Sorted(slices.Values(resources[key]))
		merged = append(merged, rule)
	}
	return append(merged, named...)
}
