package images

import (
	"maps"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

const (
	KindImage        = "Image"
	KindClusterImage = "ClusterImage"
)

type Subject struct {
	Kind      string
	Name      string
	Namespace string
	Labels    map[string]string
	Owner     metav1.OwnerReference
	Spec      computev1.ImageSpec
	ExtraCA   bool
	// RegistryCA says that the source is the hosted registry and that its
	// certificate needs the CA of RegistryCAConfigMap.
	RegistryCA bool
	// Hosted says that the source is the hosted registry.
	Hosted bool
}

func SubjectOfImage(img computev1.Image, tenant, project string) Subject {
	return Subject{
		Kind:      KindImage,
		Name:      img.Name,
		Namespace: img.Namespace,
		Labels:    imageLabels(img.Name, tenant, project),
		Owner:     controllerReference(KindImage, img.Name, img.UID),
		Spec:      img.Spec,
	}
}

func SubjectOfClusterImage(img computev1.ClusterImage) Subject {
	return Subject{
		Kind:      KindClusterImage,
		Name:      img.Name,
		Namespace: CatalogNamespace,
		Labels: map[string]string{
			commonv1.LabelKind: KindClusterImage,
			commonv1.LabelName: commonv1.LabelValue(img.Name),
		},
		Owner: controllerReference(KindClusterImage, img.Name, img.UID),
		Spec:  img.Spec,
	}
}

func imageLabels(name, tenant, project string) map[string]string {
	labels := commonv1.TenantLabels(KindImage, commonv1.LabelValue(name), tenant, project)
	if tenant == "" {
		delete(labels, commonv1.LabelTenant)
	}
	return maps.Clone(labels)
}

func controllerReference(kind, name string, uid types.UID) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion:         bedrockapi.GroupVersionOf(kind).String(),
		Kind:               kind,
		Name:               name,
		UID:                uid,
		Controller:         ptr.To(true),
		BlockOwnerDeletion: ptr.To(true),
	}
}
