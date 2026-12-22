package v1alpha1

import (
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The wanted state of the S3 user.
type BucketUserSpec struct {
	// The name that people see.
	// +optional
	DisplayName string `json:"displayName,omitempty"`
	// read or readWrite.
	// +kubebuilder:validation:Enum=read;readWrite
	Permission string `json:"permission"`
	// The buckets that the user may use.
	// +kubebuilder:validation:MaxItems=100
	// +kubebuilder:validation:items:MaxLength=63
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +listType=set
	// +optional
	Buckets []string `json:"buckets,omitempty"`
	// Block the keys of the user.
	// +optional
	Suspended bool `json:"suspended,omitempty"`
}

// The observed state of the S3 user.
type BucketUserStatus struct {
	commonv1.CommonStatus `json:",inline"`
	// The Secret with the access key and secret key.
	// +optional
	CredentialsSecret string `json:"credentialsSecret,omitempty"`
	// The ARN of the user in bucket policies.
	// +optional
	ARN string `json:"arn,omitempty"`
}

// A set of S3 access keys of a project.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=s3user
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Permission",type=string,JSONPath=`.spec.permission`
// +kubebuilder:printcolumn:name="Suspended",type=boolean,JSONPath=`.spec.suspended`
// +kubebuilder:printcolumn:name="Display Name",type=string,JSONPath=`.spec.displayName`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type BucketUser struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              BucketUserSpec   `json:"spec"`
	Status            BucketUserStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type BucketUserList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BucketUser `json:"items"`
}

// The limits of a bucket.
type BucketQuota struct {
	// The size limit.
	// +optional
	Bytes *resource.Quantity `json:"bytes,omitempty"`
	// The object count limit.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Objects *int64 `json:"objects,omitempty"`
}

// The wanted state of the bucket.
// +kubebuilder:validation:XValidation:rule="has(self.bucketName) == has(oldSelf.bucketName) && (!has(self.bucketName) || self.bucketName == oldSelf.bucketName)",message="bucketName is immutable"
type BucketSpec struct {
	// The S3 name of the bucket. Empty means a generated name.
	// +kubebuilder:validation:Pattern=`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`
	// +optional
	BucketName string `json:"bucketName,omitempty"`
	// The limits of the bucket.
	// +optional
	Quota BucketQuota `json:"quota,omitempty"`
	// Keep old versions of objects.
	// +optional
	Versioning bool `json:"versioning,omitempty"`
	// The S3 bucket policy as JSON.
	// +kubebuilder:validation:MaxLength=20480
	// +optional
	Policy string `json:"policy,omitempty"`
	// The web origins that may call the bucket from a browser.
	// +kubebuilder:validation:MaxItems=50
	// +kubebuilder:validation:items:MaxLength=253
	// +listType=set
	// +optional
	CORSOrigins []string `json:"corsOrigins,omitempty"`
	// Delete the bucket even if it holds objects.
	// +optional
	ForceDestroy bool `json:"forceDestroy,omitempty"`
}

// The size of a bucket.
type BucketUsage struct {
	// The bytes in use.
	Bytes int64 `json:"bytes"`
	// The number of objects.
	Objects int64 `json:"objects"`
	// When the usage was measured.
	SampledAt metav1.Time `json:"sampledAt"`
}

// The observed state of the bucket.
type BucketStatus struct {
	commonv1.CommonStatus `json:",inline"`
	// The S3 endpoint URL.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`
	// The S3 name of the bucket.
	// +optional
	BucketName string `json:"bucketName,omitempty"`
	// The size of the bucket.
	// +optional
	Usage *BucketUsage `json:"usage,omitempty"`
}

// An S3 bucket of a project.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=bucket
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Bucket",type=string,JSONPath=`.status.bucketName`
// +kubebuilder:printcolumn:name="Bytes",type=integer,JSONPath=`.status.usage.bytes`
// +kubebuilder:printcolumn:name="Objects",type=integer,JSONPath=`.status.usage.objects`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Bucket struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              BucketSpec   `json:"spec"`
	Status            BucketStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type BucketList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Bucket `json:"items"`
}

func init() {
	SchemeBuilder.Register(&BucketUser{}, &BucketUserList{}, &Bucket{}, &BucketList{})
}
