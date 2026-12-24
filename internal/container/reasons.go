package container

import (
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
)

const (
	ReasonNotInProject           = "NotInProject"
	ReasonInvalidSpec            = "InvalidSpec"
	ReasonSubnetNotFound         = "SubnetNotFound"
	ReasonSubnetNotReady         = "SubnetNotReady"
	ReasonNoDNSServers           = "NoDNSServers"
	ReasonAddressOutsideSubnet   = network.ReasonAddressOutsideSubnet
	ReasonAddressReserved        = network.ReasonAddressReserved
	ReasonAddressInUse           = network.ReasonAddressInUse
	ReasonSecurityGroupNotReady  = "SecurityGroupNotReady"
	ReasonWaitingForDefaultGroup = "WaitingForDefaultSecurityGroup"
	ReasonShareNotFound          = "ShareNotFound"
	ReasonShareNotReady          = "ShareNotReady"
	ReasonRuntimeUnavailable     = "RuntimeUnavailable"
	ReasonPullSecretNotFound     = "PullSecretNotFound"
	ReasonApplyFailed            = "ApplyFailed"
	ReasonNameConflict           = "NameConflict"
	ReasonQuotaExceeded          = "QuotaExceeded"
	ReasonDeploying              = "Deploying"
	ReasonRunning                = "Running"
	ReasonStopped                = "Stopped"
	ReasonFailed                 = "Failed"
	ReasonImagePullFailed        = "ImagePullFailed"
	ReasonContainerConfigError   = "ContainerConfigError"
	ReasonSecretNotFound         = "SecretNotFound"
	ReasonSecretTypeInvalid      = "SecretTypeInvalid"
	ReasonKataUnavailable        = "KataUnavailable"
	ReasonBuildDisabled          = "BuildDisabled"
	ReasonTimeout                = "Timeout"
	ReasonJobMissing             = "JobMissing"
	ReasonStarting               = "Starting"
	ReasonSucceeded              = "Succeeded"
	ReasonCloneFailed            = "CloneFailed"
	ReasonBuildFailed            = "BuildFailed"
	ReasonPushFailed             = "PushFailed"
	ReasonInvalidMirrors         = "InvalidEntries"

	ReasonManagedEgressNotConfigured = "ManagedEgressNotConfigured"
)

func Reasons() []string {
	return []string{
		ReasonNotInProject, ReasonInvalidSpec, ReasonSubnetNotFound, ReasonSubnetNotReady,
		ReasonAddressOutsideSubnet, ReasonAddressReserved, ReasonAddressInUse,
		ReasonSecurityGroupNotReady, ReasonWaitingForDefaultGroup,
		ReasonShareNotFound, ReasonShareNotReady,
		ReasonRuntimeUnavailable, ReasonPullSecretNotFound, ReasonApplyFailed, ReasonNameConflict,
		ReasonQuotaExceeded, ReasonDeploying, ReasonRunning, ReasonStopped, ReasonFailed, ReasonImagePullFailed, ReasonContainerConfigError,
		commonv1.ReasonProjectSuspended,
	}
}

func BuildReasons() []string {
	return []string{
		ReasonNotInProject, ReasonBuildDisabled, ReasonInvalidSpec, ReasonSubnetNotFound, ReasonSubnetNotReady,
		ReasonManagedEgressNotConfigured, ReasonNoDNSServers, ReasonWaitingForDefaultGroup,
		ReasonSecretNotFound, ReasonSecretTypeInvalid, ReasonKataUnavailable, ReasonApplyFailed, ReasonNameConflict,
		ReasonStarting, ReasonRunning, ReasonSucceeded, ReasonFailed, ReasonCloneFailed, ReasonBuildFailed, ReasonPushFailed, ReasonTimeout,
		ReasonImagePullFailed, ReasonContainerConfigError, ReasonJobMissing, commonv1.ReasonProjectSuspended,
	}
}
