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

// ScopeGroupPrefix starts the name of a scope group. The groups of users and of
// identity providers must not start with it.
const ScopeGroupPrefix = "scope:"

// ScopeClaim names the scope group of a role in one project, as a token does.
func ScopeClaim(namespace, role string) string {
	return ScopeGroupPrefix + namespace + ":" + role
}

// ScopeGroup is the group that has a role in one project, as Kubernetes does.
func ScopeGroup(namespace, role string) string {
	return AuthnPrefix + ScopeClaim(namespace, role)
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
