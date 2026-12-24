package compute

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
)

const (
	AnnotationRestoreHold = commonv1.AnnotationRestoreHold
	AnnotationExpiresAt   = "bedrock.cloudyfolks.io/expires-at"
	// AnnotationDefaultDiskBus marks a KubeVirt VM rendered with virtio as
	// the default disk bus. A VM without it predates that default.
	AnnotationDefaultDiskBus = "bedrock.cloudyfolks.io/default-disk-bus"
	DefaultSubnetName        = "default"
)

const (
	ConditionNetworkReady          = "NetworkReady"
	ConditionGuestAgent            = "GuestAgentConnected"
	ConditionLiveMigratable        = "LiveMigratable"
	ConditionRestartRequired       = "RestartRequired"
	ReasonNotInProject             = "NotInProject"
	ReasonInvalidSpec              = "InvalidSpec"
	ReasonInvalidUserData          = "InvalidUserData"
	ReasonImageNotFound            = "ImageNotFound"
	ReasonImageNotReady            = "ImageNotReady"
	ReasonImageWrongType           = "ImageWrongType"
	ReasonRootDiskTooSmall         = "RootDiskTooSmall"
	ReasonInstanceTypeNotFound     = "InstanceTypeNotFound"
	ReasonPreferenceNotFound       = "PreferenceNotFound"
	ReasonSubnetNotReady           = "SubnetNotReady"
	ReasonAddressOutsideSubnet     = network.ReasonAddressOutsideSubnet
	ReasonAddressReserved          = network.ReasonAddressReserved
	ReasonAddressInUse             = network.ReasonAddressInUse
	ReasonSecurityGroupNotReady    = "SecurityGroupNotReady"
	ReasonSSHKeyNotReady           = "SSHKeyNotReady"
	ReasonVolumeNotFound           = "VolumeNotFound"
	ReasonVolumeTypeNotFound       = "VolumeTypeNotFound"
	ReasonVolumeTypeNotReady       = "VolumeTypeNotReady"
	ReasonTypeMismatch             = "TypeMismatch"
	ReasonTooSmallForEncryptedCopy = "TooSmallForEncryptedCopy"
	ReasonSourceInUse              = "SourceInUse"
	ReasonVolumeInUse              = "VolumeInUse"
	ReasonRootVolumeSwapPending    = "RootVolumeSwapPending"
	ReasonVolumeNotUsable          = "VolumeNotUsable"
	ReasonRestoreInProgress        = "RestoreInProgress"
	ReasonApplyFailed              = "ApplyFailed"
	ReasonNoDedicatedCPUHost       = "NoDedicatedCPUHost"
	ReasonQuotaExceeded            = "QuotaExceeded"
	ReasonUnschedulable            = "Unschedulable"
	ReasonNameConflict             = "NameConflict"
	ReasonNameTaken                = "NameTaken"
	ReasonWaitingForDefaultGroup   = "WaitingForDefaultSecurityGroup"
	ReasonRunning                  = "Running"
	ReasonMigrating                = "Migrating"
	ReasonStopped                  = "Stopped"
	ReasonStarting                 = "Starting"
	ReasonStopping                 = "Stopping"
	ReasonFailed                   = "Failed"
	ReasonSourceNotReady           = "SourceNotReady"
	ReasonExpansionUnsupported     = "ExpansionNotSupported"
	ReasonInUse                    = "InUse"
	ReasonNoSnapshotClass          = "NoSnapshotClass"
	ReasonShareNotFound            = "ShareNotFound"
	ReasonShareNotReady            = "ShareNotReady"
)

func RootClaimName(vm string) string {
	return vm + "-root"
}

func CloudInitSecretName(vm string) string {
	return vm + "-cloudinit"
}

func CDROMClaimName(vm string, index int) string {
	return fmt.Sprintf("%s-cdrom-%d", vm, index)
}

func OwnerLabels(kind, name string, ns corev1.Namespace) (map[string]string, bool) {
	tenant, project := ns.Labels[commonv1.LabelTenant], ns.Labels[commonv1.LabelProject]
	if tenant == "" || project == "" {
		return nil, false
	}
	return commonv1.TenantLabels(kind, name, tenant, project), true
}

func controllerRef(kind string, owner metav1.Object) metav1.OwnerReference {
	controller, block := true, true
	return metav1.OwnerReference{
		APIVersion:         bedrockapi.GroupVersionOf(kind).String(),
		Kind:               kind,
		Name:               owner.GetName(),
		UID:                owner.GetUID(),
		Controller:         &controller,
		BlockOwnerDeletion: &block,
	}
}

func OwnerRef(vm computev1.VirtualMachine) metav1.OwnerReference {
	return controllerRef("VirtualMachine", &vm)
}
