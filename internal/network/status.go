package network

import (
	"context"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const (
	waitRequeue        = 5 * time.Second
	terminatingRequeue = 10 * time.Second
)

func trueCondition(conditionType string, generation int64, reason string) metav1.Condition {
	return metav1.Condition{Type: conditionType, Status: metav1.ConditionTrue, Reason: reason, ObservedGeneration: generation}
}

func falseCondition(conditionType string, generation int64, reason, message string) metav1.Condition {
	return metav1.Condition{Type: conditionType, Status: metav1.ConditionFalse, Reason: reason, Message: message, ObservedGeneration: generation}
}

func violationCondition(conditionType string, generation int64, v *Violation) metav1.Condition {
	return falseCondition(conditionType, generation, v.Reason, v.Message)
}

func withCondition(existing []metav1.Condition, cond metav1.Condition) []metav1.Condition {
	conditions := slices.Clone(existing)
	commonv1.SetCondition(&conditions, cond)
	return conditions
}

func withRangePolicy(existing []metav1.Condition, generation int64, breach *Violation) []metav1.Condition {
	return withPolicy(existing, ConditionRangePolicy, generation, breach)
}

func withVRFPolicy(existing []metav1.Condition, generation int64, breach *Violation) []metav1.Condition {
	return withPolicy(existing, ConditionVRFPolicy, generation, breach)
}

func withPolicy(existing []metav1.Condition, conditionType string, generation int64, breach *Violation) []metav1.Condition {
	conditions := slices.Clone(existing)
	if breach == nil {
		meta.RemoveStatusCondition(&conditions, conditionType)
		return conditions
	}
	commonv1.SetCondition(&conditions, violationCondition(conditionType, generation, breach))
	return conditions
}

func applyStatus(ctx context.Context, c client.Client, body client.Object) error {
	if err := ssa.ApplyStatus(ctx, c, body, networkv1.NetworkFieldManager); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "write the status", "object", client.ObjectKeyFromObject(body).String())
		return err
	}
	return nil
}
