package v1alpha1

func TenantLabels(kind, name, tenant, project string) map[string]string {
	labels := map[string]string{
		LabelKind:   kind,
		LabelName:   name,
		LabelTenant: tenant,
	}
	if project != "" {
		labels[LabelProject] = project
	}
	return labels
}
