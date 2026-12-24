package compute

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	k8sstoragev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/internal/images"
)

func encryptedClass(class k8sstoragev1.StorageClass) bool {
	return class.Parameters["encrypted"] == "true"
}

// roomForHeader refuses a copy of all bytes of a plain source into an
// encrypted disk that is not larger: the LUKS header takes 16 MiB of it.
func roomForHeader(sizeGi, sourceGi int32) *Gate {
	if sizeGi > sourceGi {
		return nil
	}
	return gateOf(ReasonTooSmallForEncryptedCopy, "an encrypted disk that copies %dGi needs at least %dGi: the encryption header takes part of the disk", sourceGi, sourceGi+1)
}

// encryptedCopy turns the image of a new disk of the class into one that CDI
// copies from the source claim of the golden snapshot, when the class encrypts.
func encryptedCopy(ctx context.Context, c client.Reader, className string, sizeGi int32, image ResolvedImage) (ResolvedImage, *Gate, error) {
	var class k8sstoragev1.StorageClass
	if err := c.Get(ctx, client.ObjectKey{Name: className}, &class); err != nil || !encryptedClass(class) {
		return image, nil, client.IgnoreNotFound(err)
	}
	if gate := roomForHeader(sizeGi, image.SizeGi); gate != nil {
		return image, gate, nil
	}
	waiting := gateOf(ReasonImageNotReady, "the image has no source claim for encrypted disks yet: it needs room in the storage quota of the project of the image")
	source := emptyOf(images.DataSourceGVK)
	if err := c.Get(ctx, client.ObjectKey{Namespace: image.Namespace, Name: image.DataSource}, source); err != nil {
		if notFound(err) {
			return image, waiting, nil
		}
		return image, nil, err
	}
	// A DataSource of a claim needs no snapshot restored.
	if claim, _, _ := unstructured.NestedString(source.Object, "spec", "source", "pvc", "name"); claim != "" {
		image.CopyClaim = claim
		return image, nil, nil
	}
	snapshot, _, _ := unstructured.NestedString(source.Object, "spec", "source", "snapshot", "name")
	if snapshot == "" {
		return image, waiting, nil
	}
	var pvc corev1.PersistentVolumeClaim
	err := c.Get(ctx, client.ObjectKey{Namespace: image.Namespace, Name: images.CopySourceName(snapshot)}, &pvc)
	if notFound(err) || (err == nil && pvc.Labels[images.LabelCopySource] != "true") {
		return image, waiting, nil
	}
	if err != nil {
		return image, nil, err
	}
	image.CopyClaim = pvc.Name
	return image, nil, nil
}
