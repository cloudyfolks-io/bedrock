// Package storagequota names the storage quota of a project and says why it
// refuses a claim.
package storagequota

import (
	"strings"

	corev1 "k8s.io/api/core/v1"

	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
)

const classKeySuffix = ".storageclass.storage.k8s.io/requests.storage"

// Key is the resource by which a ResourceQuota limits the claims of a volume
// type: those of its StorageClass, whose name follows from the name of the type.
func Key(volumeType string) corev1.ResourceName {
	return corev1.ResourceName(storagev1.ClassOfType(volumeType) + classKeySuffix)
}

// TypeOfKey is the volume type that a resource of a ResourceQuota limits, or
// empty for any other resource.
func TypeOfKey(name corev1.ResourceName) string {
	class, found := strings.CutSuffix(string(name), classKeySuffix)
	if !found {
		return ""
	}
	return storagev1.TypeOfClass(class)
}
