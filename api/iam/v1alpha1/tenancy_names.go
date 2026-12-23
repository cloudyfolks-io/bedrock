package v1alpha1

const (
	RoleProjectOwner  = "bedrock-project-owner"
	RoleProjectEditor = "bedrock-project-editor"
	RoleProjectViewer = "bedrock-project-viewer"
	RoleProjectMember = "bedrock-project-member"
)

// CustomClusterRole is the ClusterRole, and the RoleBinding, of a Role.
func CustomClusterRole(role string) string {
	return "bedrock:role:" + role
}

// ScopeGroup is the group that has a role in one project.
func ScopeGroup(namespace, role string) string {
	return AuthnPrefix + "scope:" + namespace + ":" + role
}

func TenantOwnerClusterRole(tenant string) string {
	return "tenant:" + tenant + ":owner"
}

func ProjectNamespace(tenant, project string) string {
	return tenant + "-" + project
}

func DefaultNetworkName(tenant string) string {
	return tenant
}
