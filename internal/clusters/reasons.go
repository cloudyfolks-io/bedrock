package clusters

import (
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
)

const (
	ReasonNotInProject             = "NotInProject"
	ReasonInvalidSpec              = "InvalidSpec"
	ReasonAddonDisabled            = "AddonDisabled"
	ReasonSubnetNotFound           = "SubnetNotFound"
	ReasonSubnetNotReady           = "SubnetNotReady"
	ReasonNoExternalPath           = "NoExternalPath"
	ReasonSecurityGroupNotReady    = "SecurityGroupNotReady"
	ReasonCIDROverlap              = "CIDROverlap"
	ReasonVersionNotAllowed        = "VersionNotAllowed"
	ReasonRuntimeUnavailable       = "RuntimeUnavailable"
	ReasonTenantManagementRequired = "TenantManagementRequired"
	ReasonNotEnoughHosts           = "NotEnoughHosts"
	ReasonAPIAddressPending        = "APIAddressPending"
	ReasonAddressOutsideSubnet     = network.ReasonAddressOutsideSubnet
	ReasonAddressReserved          = network.ReasonAddressReserved
	ReasonAddressInUse             = network.ReasonAddressInUse
	ReasonExcludeIPsInvalid        = network.ReasonExcludeIPsInvalid
	ReasonApplyFailed              = "ApplyFailed"
	ReasonNameConflict             = "NameConflict"
	ReasonQuotaExceeded            = "QuotaExceeded"
	ReasonControlPlaneNotReady     = "ControlPlaneNotReady"
	ReasonWorkersNotReady          = "WorkersNotReady"
	ReasonWorkerFailed             = "WorkerFailed"
	ReasonWorkerCleanupPending     = "WorkerCleanupPending"
	ReasonSuspending               = "Suspending"
	ReasonSuspended                = "Suspended"
	ReasonReady                    = "Ready"
	ReasonDeleting                 = "Deleting"
)

func Reasons() []string {
	return []string{
		ReasonNotInProject, ReasonInvalidSpec, ReasonAddonDisabled, ReasonSubnetNotFound, ReasonSubnetNotReady,
		ReasonNoExternalPath, ReasonSecurityGroupNotReady, ReasonCIDROverlap, ReasonVersionNotAllowed, ReasonRuntimeUnavailable,
		ReasonTenantManagementRequired, ReasonNotEnoughHosts, ReasonAPIAddressPending,
		ReasonAddressOutsideSubnet, ReasonAddressReserved, ReasonAddressInUse, ReasonAddressExhausted, ReasonExcludeIPsInvalid,
		ReasonApplyFailed, ReasonNameConflict, ReasonQuotaExceeded, ReasonControlPlaneNotReady, ReasonWorkersNotReady, ReasonWorkerFailed, ReasonWorkerCleanupPending,
		ReasonSuspending, ReasonSuspended, ReasonReady, ReasonDeleting, commonv1.ReasonProjectSuspended,
	}
}
