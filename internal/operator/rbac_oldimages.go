package operator

import (
	"slices"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// operatorMadeResources are the custom resources whose CRDs no release holds:
// the operators of the release, and those of the database engines, make them.
var operatorMadeResources = map[string]string{
	"aaq.kubevirt.io":          "aaqjobqueueconfigs aaqs applicationawareappliedclusterresourcequotas applicationawareclusterresourcequotas applicationawareresourcequotas",
	"backup.kubevirt.io":       "virtualmachinebackups virtualmachinebackuptrackers",
	"barmancloud.cnpg.io":      "objectstores",
	"cdi.kubevirt.io":          "cdiconfigs cdis dataimportcrons datasources datavolumes objecttransfers openstackvolumepopulators ovirtvolumepopulators storageprofiles volumeclonesources volumeimportsources volumeuploadsources",
	"clone.kubevirt.io":        "virtualmachineclones",
	"etcd.k0sproject.io":       "etcdmembers",
	"export.kubevirt.io":       "virtualmachineexports",
	"forklift.cdi.kubevirt.io": "openstackvolumepopulators ovirtvolumepopulators",
	"helm.k0sproject.io":       "charts",
	"instancetype.kubevirt.io": "virtualmachineclusterinstancetypes virtualmachineclusterpreferences virtualmachineinstancetypes virtualmachinepreferences",
	"k0s.k0sproject.io":        "clusterconfigs",
	"kubevirt.io":              "kubevirts virtualmachineinstancemigrations virtualmachineinstancepresets virtualmachineinstancereplicasets virtualmachineinstances virtualmachines",
	"migrations.kubevirt.io":   "migrationpolicies",
	"plugin.kubevirt.io":       "plugins",
	"pool.kubevirt.io":         "virtualmachinepools",
	"postgresql.cnpg.io":       "backups clusterimagecatalogs clusters databaseroles databases failoverquorums imagecatalogs poolers publications scheduledbackups subscriptions",
	"ps.percona.com":           "perconaservermysqlbackups perconaservermysqlclustersets perconaservermysqlrestores perconaservermysqls",
	"snapshot.kubevirt.io":     "virtualmachinerestores virtualmachinesnapshotcontents virtualmachinesnapshots",
	"template.kubevirt.io":     "virtualmachinetemplaterequests virtualmachinetemplates",
}

// oldImagesRules let OldImages list every object that can name an image.
func oldImagesRules(bundle release.Bundle) []rbacv1.PolicyRule {
	list := []string{"list"}
	rules := []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps", "pods", "podtemplates", "replicationcontrollers"}, Verbs: list}}
	for group, resources := range operatorMadeResources {
		rules = append(rules, rbacv1.PolicyRule{APIGroups: []string{group}, Resources: strings.Fields(resources), Verbs: list})
	}
	for _, obj := range slices.Concat(releaseObjects(bundle), addonObjects(bundle)) {
		if obj.GetKind() != "CustomResourceDefinition" {
			continue
		}
		group, _, _ := unstructured.NestedString(obj.Object, "spec", "group")
		plural, _, _ := unstructured.NestedString(obj.Object, "spec", "names", "plural")
		if group == "" || plural == "" || group == v1alpha1.GroupVersion.Group {
			continue
		}
		rules = append(rules, rbacv1.PolicyRule{APIGroups: []string{group}, Resources: []string{plural}, Verbs: list})
	}
	return rules
}
