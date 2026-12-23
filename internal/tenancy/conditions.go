package tenancy

import (
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
)

const (
	ConditionNetworkReady   = "NetworkReady"
	ConditionOwnersBound    = "OwnersBound"
	ConditionWithinQuota    = "WithinQuota"
	ConditionAdmitted       = "Admitted"
	ConditionNamespaceReady = "NamespaceReady"
	ConditionSubnetReady    = "SubnetReady"
	ConditionQuotaReady     = "QuotaReady"
	ConditionAccessReady    = "AccessReady"
	ConditionSuspended      = "Suspended"

	ConditionProviderNetworksKnown = "ProviderNetworksKnown"
)

const (
	ReasonAvailable            = "Available"
	ReasonBound                = "Bound"
	ReasonWithinQuota          = "WithinQuota"
	ReasonWaitingForNetwork    = "WaitingForNetwork"
	ReasonApplyFailed          = "ApplyFailed"
	ReasonProjectsOverQuota    = "ProjectsOverQuota"
	ReasonAllocationOverQuota  = "AllocationOverQuota"
	ReasonAdmitted             = "Admitted"
	ReasonTenantNotFound       = "TenantNotFound"
	ReasonProjectQuotaExceeded = "ProjectQuotaExceeded"
	ReasonTenantQuotaExceeded  = "TenantQuotaExceeded"
	ReasonCreated              = "Created"
	ReasonNamespaceConflict    = "NamespaceConflict"
	ReasonNamespaceTerminating = "NamespaceTerminating"
	ReasonReady                = "Ready"
	ReasonWaitingForSubnet     = "WaitingForSubnet"
	ReasonCIDRExhausted        = "CIDRExhausted"
	ReasonApplied              = "Applied"
	ReasonQuotaUnavailable     = "QuotaUnavailable"
	ReasonQuotaRequired        = "QuotaRequired"
	ReasonPending              = "Pending"
	ReasonSettingInvalid       = "SettingInvalid"
	ReasonRuleNotAllowed       = "RuleNotAllowed"
	ReasonRoleNotFound         = "RoleNotFound"
	ReasonProjectSuspended     = "ProjectSuspended"
	ReasonTenantSuspended      = "TenantSuspended"
	ReasonNotSuspended         = "NotSuspended"
)

func withCondition(conditions []metav1.Condition, next metav1.Condition) []metav1.Condition {
	cloned := slices.Clone(conditions)
	commonv1.SetCondition(&cloned, next)
	return cloned
}

const (
	ReasonWaitingForProjects   = "WaitingForProjects"
	ReasonWaitingForNamespaces = "WaitingForNamespaces"
	ReasonWaitingForRoles      = "WaitingForRoles"
	ReasonSettled              = "Settled"
	ReasonHealthy              = "Healthy"
)

func conditionOn(generation int64, conditionType string, status metav1.ConditionStatus, reason, message string) metav1.Condition {
	return metav1.Condition{Type: conditionType, Status: status, Reason: reason, Message: message, ObservedGeneration: generation}
}

func withConditions(base []metav1.Condition, next ...metav1.Condition) []metav1.Condition {
	merged := slices.Clone(base)
	for _, condition := range next {
		merged = withCondition(merged, condition)
	}
	return merged
}

func suspendedCondition(generation int64, project, tenant bool) metav1.Condition {
	switch {
	case project:
		return conditionOn(generation, ConditionSuspended, metav1.ConditionTrue, ReasonProjectSuspended, "")
	case tenant:
		return conditionOn(generation, ConditionSuspended, metav1.ConditionTrue, ReasonTenantSuspended, "")
	}
	return conditionOn(generation, ConditionSuspended, metav1.ConditionFalse, ReasonNotSuspended, "")
}

func firstNotTrue(generation int64, dependencies ...metav1.Condition) metav1.Condition {
	for _, dependency := range dependencies {
		if dependency.Status != metav1.ConditionTrue {
			return conditionOn(generation, commonv1.ConditionReady, metav1.ConditionFalse, dependency.Reason, dependency.Message)
		}
	}
	return conditionOn(generation, commonv1.ConditionReady, metav1.ConditionTrue, ReasonReady, "")
}

func flagged(generation int64, conditionType, idleReason string, conditions []metav1.Condition, reasons ...string) metav1.Condition {
	for _, condition := range conditions {
		if condition.Status == metav1.ConditionFalse && slices.Contains(reasons, condition.Reason) {
			return conditionOn(generation, conditionType, metav1.ConditionTrue, condition.Reason, condition.Message)
		}
	}
	return conditionOn(generation, conditionType, metav1.ConditionFalse, idleReason, "")
}
