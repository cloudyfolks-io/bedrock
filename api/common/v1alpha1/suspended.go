package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ReasonProjectSuspended is the reason of a workload that is stopped because
// its project is suspended.
const ReasonProjectSuspended = "ProjectSuspended"

// AnnotationStoppedBySuspension is on a workload that the suspension stopped, so
// that a resume starts what ran and nothing else.
const AnnotationStoppedBySuspension = "bedrock.cloudyfolks.io/stopped-by-suspension"

// Suspended says whether the namespace is the one of a suspended project.
func Suspended(namespace metav1.Object) bool {
	return namespace.GetLabels()[LabelSuspended] == "true"
}
