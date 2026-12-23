package v1alpha1

import (
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The wanted state of the role.
type RoleSpec struct {
	// The Tenant that owns the role. A role with no tenant is for every tenant.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=30
	// +kubebuilder:validation:Pattern=`^[a-z0-9]+$`
	TenantRef string `json:"tenantRef,omitempty"`
	// What the role is for.
	// +optional
	Description string `json:"description,omitempty"`
	// The rights in the namespace of a project. They must be rights that the project role editor has.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:XValidation:rule="self.all(r, has(r.apiGroups) && size(r.apiGroups) > 0 && has(r.resources) && size(r.resources) > 0 && size(r.verbs) > 0)",message="a rule names apiGroups, resources and verbs"
	// +kubebuilder:validation:XValidation:rule="self.all(r, !has(r.nonResourceURLs) || size(r.nonResourceURLs) == 0)",message="a rule has no nonResourceURLs"
	// +kubebuilder:validation:XValidation:rule="self.all(r, (!has(r.apiGroups) || size(r.apiGroups) <= 16) && (!has(r.resources) || size(r.resources) <= 64) && size(r.verbs) <= 16 && (!has(r.resourceNames) || size(r.resourceNames) <= 64))",message="a rule has at most 16 apiGroups, 64 resources, 16 verbs and 64 resourceNames"
	// +listType=atomic
	Rules []rbacv1.PolicyRule `json:"rules"`
}

// The observed state of the role.
type RoleStatus struct {
	commonv1.CommonStatus `json:",inline"`
}

// A set of rights that members of a project can have.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=prole
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Tenant",type=string,JSONPath=`.spec.tenantRef`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label"
// +kubebuilder:validation:XValidation:rule="!(self.metadata.name in ['owner', 'editor', 'viewer', 'member'])",message="the name is a built-in role"
// +kubebuilder:validation:XValidation:rule="!has(self.spec.tenantRef) || self.metadata.name.startsWith(self.spec.tenantRef + '-')",message="the name of a tenant role must start with the tenant name and a hyphen"
// +kubebuilder:validation:XValidation:rule="has(oldSelf.spec.tenantRef) == has(self.spec.tenantRef) && (!has(self.spec.tenantRef) || self.spec.tenantRef == oldSelf.spec.tenantRef)",message="tenantRef is immutable"
type Role struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              RoleSpec   `json:"spec"`
	Status            RoleStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type RoleList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Role `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Role{}, &RoleList{})
}
