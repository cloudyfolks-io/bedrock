package backup

import (
	corev1 "k8s.io/api/core/v1"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
)

type Scope struct{ Namespace, Tenant, Project string }

func ScopeOf(ns corev1.Namespace) (Scope, bool) {
	tenant, project := ns.Labels[commonv1.LabelTenant], ns.Labels[commonv1.LabelProject]
	if tenant == "" || project == "" {
		return Scope{}, false
	}
	return Scope{Namespace: ns.Name, Tenant: tenant, Project: project}, true
}
