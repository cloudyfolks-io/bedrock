package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
)

// BackupUIDLabel names the VirtualMachineBackup that made a Velero Backup or
// Schedule. A VirtualMachineBackup that is deleted and created again under the
// same name has a new UID: it must not take the Velero backups of the old one,
// which stay in the velero namespace on purpose (restore of a deleted VM, a
// removed backup target).
const BackupUIDLabel = "bedrock.cloudyfolks.io/backup-uid"

// oneShotName is the name of the Velero Backup of a one-shot
// VirtualMachineBackup: the same for one object across operator restarts, a
// new one for an object created again under the same name.
func oneShotName(namespace, name, uid string) string {
	if uid == "" {
		return VeleroName("vmb", namespace, name)
	}
	cut := name
	if len(cut) > nameCut {
		cut = cut[:nameCut]
	}
	cut = strings.TrimRight(cut, "-.")
	sum := sha256.Sum256([]byte(namespace + "/" + name + "/" + uid))
	return "vmb-" + cut + "-" + hex.EncodeToString(sum[:])[:hashLength]
}

// withOwner labels the desired Velero object, and the Backups a Schedule
// makes, with the UID of the VirtualMachineBackup, and gives a one-shot Backup
// its own name.
func withOwner(obj *unstructured.Unstructured, vmb storagev1.VirtualMachineBackup, scope Scope) *unstructured.Unstructured {
	uid := string(vmb.UID)
	if uid == "" {
		return obj
	}
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[BackupUIDLabel] = uid
	obj.SetLabels(labels)
	switch obj.GetKind() {
	case "Backup":
		obj.SetName(oneShotName(scope.Namespace, vmb.Name, uid))
	case "Schedule":
		if template, ok, _ := unstructured.NestedMap(obj.Object, "spec", "template"); ok {
			templateLabels, _, _ := unstructured.NestedStringMap(template, "metadata", "labels")
			if templateLabels == nil {
				templateLabels = map[string]string{}
			}
			templateLabels[BackupUIDLabel] = uid
			_ = unstructured.SetNestedStringMap(template, templateLabels, "metadata", "labels")
			_ = unstructured.SetNestedMap(obj.Object, template, "spec", "template")
		}
	}
	return obj
}

// ownedBackups keeps the Velero Backups of this VirtualMachineBackup. A
// Backup with the UID label belongs to the object with that UID. A Backup
// without it was made by an older release; it belongs to this object only if
// it was created after it, since an older one was left by a former object of
// the same name.
func ownedBackups(vmb storagev1.VirtualMachineBackup, backups []unstructured.Unstructured) []unstructured.Unstructured {
	var owned []unstructured.Unstructured
	for _, backup := range backups {
		uid, labelled := backup.GetLabels()[BackupUIDLabel]
		switch {
		case labelled && uid == string(vmb.UID):
			owned = append(owned, backup)
		case labelled:
		case vmb.UID == "" || !backup.GetCreationTimestamp().Time.Before(vmb.CreationTimestamp.Time):
			owned = append(owned, backup)
		}
	}
	return owned
}
