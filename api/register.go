// Package api registers the kinds of every API group of Bedrock.
package api

import (
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
)

var builder = runtime.NewSchemeBuilder(platformv1.AddToScheme, iamv1.AddToScheme, computev1.AddToScheme, networkv1.AddToScheme, storagev1.AddToScheme, databasev1.AddToScheme, registryv1.AddToScheme)

// AddToScheme registers the kinds of every group.
var AddToScheme = builder.AddToScheme

// Groups lists the API groups of Bedrock.
func Groups() []string {
	return []string{platformv1.GroupVersion.Group, iamv1.GroupVersion.Group, computev1.GroupVersion.Group, networkv1.GroupVersion.Group, storagev1.GroupVersion.Group, databasev1.GroupVersion.Group, registryv1.GroupVersion.Group}
}

var resources = map[string]schema.GroupVersion{
	"addons":                 platformv1.GroupVersion,
	"apitokens":              iamv1.GroupVersion,
	"authcodes":              iamv1.GroupVersion,
	"authrequests":           iamv1.GroupVersion,
	"buckets":                storagev1.GroupVersion,
	"bucketusers":            storagev1.GroupVersion,
	"buildconfigs":           computev1.GroupVersion,
	"builds":                 computev1.GroupVersion,
	"clusterconfigs":         platformv1.GroupVersion,
	"clusterimages":          computev1.GroupVersion,
	"clusters":               platformv1.GroupVersion,
	"containers":             computev1.GroupVersion,
	"credentials":            iamv1.GroupVersion,
	"databaseclasses":        databasev1.GroupVersion,
	"databases":              databasev1.GroupVersion,
	"databaseschemas":        databasev1.GroupVersion,
	"databaseusers":          databasev1.GroupVersion,
	"databaseversions":       databasev1.GroupVersion,
	"devicerequests":         iamv1.GroupVersion,
	"dnszones":               networkv1.GroupVersion,
	"elasticips":             networkv1.GroupVersion,
	"factorproviders":        iamv1.GroupVersion,
	"fileshares":             storagev1.GroupVersion,
	"groups":                 iamv1.GroupVersion,
	"hosts":                  platformv1.GroupVersion,
	"identityproviders":      iamv1.GroupVersion,
	"images":                 computev1.GroupVersion,
	"internetgateways":       networkv1.GroupVersion,
	"kubernetesclusters":     computev1.GroupVersion,
	"loadbalancers":          networkv1.GroupVersion,
	"networkpeerings":        networkv1.GroupVersion,
	"networks":               networkv1.GroupVersion,
	"oauthclients":           iamv1.GroupVersion,
	"projects":               iamv1.GroupVersion,
	"refreshtokens":          iamv1.GroupVersion,
	"registries":             registryv1.GroupVersion,
	"registrycredentials":    registryv1.GroupVersion,
	"registrymirrors":        registryv1.GroupVersion,
	"roles":                  iamv1.GroupVersion,
	"securitygroups":         networkv1.GroupVersion,
	"serviceaccounts":        iamv1.GroupVersion,
	"sessions":               iamv1.GroupVersion,
	"settings":               platformv1.GroupVersion,
	"signingkeys":            iamv1.GroupVersion,
	"sshkeys":                computev1.GroupVersion,
	"subnets":                networkv1.GroupVersion,
	"tenants":                iamv1.GroupVersion,
	"users":                  iamv1.GroupVersion,
	"virtualmachinebackups":  storagev1.GroupVersion,
	"virtualmachinerestores": storagev1.GroupVersion,
	"virtualmachines":        computev1.GroupVersion,
	"volumes":                storagev1.GroupVersion,
	"volumesnapshots":        storagev1.GroupVersion,
	"volumetypes":            storagev1.GroupVersion,
}

var kinds = func() *runtime.Scheme {
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		panic(err)
	}
	return scheme
}()

// GroupVersionOf returns the group version of a kind, or an empty one for a
// kind that no group of Bedrock has.
func GroupVersionOf(kind string) schema.GroupVersion {
	for _, group := range Groups() {
		gv := schema.GroupVersion{Group: group, Version: "v1alpha1"}
		if kinds.Recognizes(gv.WithKind(kind)) {
			return gv
		}
	}
	return schema.GroupVersion{}
}

// GroupVersionOfResource returns the group version of a resource, such as
// virtualmachines or virtualmachines/status, or an empty one.
func GroupVersionOfResource(resource string) schema.GroupVersion {
	name, _, _ := strings.Cut(resource, "/")
	return resources[name]
}

// Serves says whether group is an API group of Bedrock.
func Serves(group string) bool {
	return slices.Contains(Groups(), group)
}
