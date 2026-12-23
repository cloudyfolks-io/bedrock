package images

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

const settingAdditionalCA = "platform.additional-ca"

func AdditionalCAPEM(ctx context.Context, c client.Reader) (string, error) {
	return settingValue(ctx, c, settingAdditionalCA)
}

var ErrForeignConfigMap = errors.New("a ConfigMap that Bedrock does not manage has the same name")

func ApplyAdditionalCA(ctx context.Context, c client.Client, namespace, pem string) error {
	return applyCA(ctx, c, namespace, AdditionalCAConfigMap, pem)
}

func applyCA(ctx context.Context, c client.Client, namespace, name, pem string) error {
	var existing corev1.ConfigMap
	err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &existing)
	switch {
	case apierrors.IsNotFound(err):
		return c.Create(ctx, caConfigMap(namespace, name, pem), client.FieldOwner(computev1.ImagesFieldManager))
	case err != nil:
		return err
	case !ownedByImages(existing, name):
		return fmt.Errorf("configmap %s/%s: %w", namespace, name, ErrForeignConfigMap)
	case existing.Data[AdditionalCAKey] == pem:
		return nil
	}
	existing.Data = map[string]string{AdditionalCAKey: pem}
	return c.Update(ctx, &existing, client.FieldOwner(computev1.ImagesFieldManager))
}

func RemoveAdditionalCA(ctx context.Context, c client.Client, namespace string) error {
	return removeCA(ctx, c, namespace, AdditionalCAConfigMap)
}

func removeCA(ctx context.Context, c client.Client, namespace, name string) error {
	var existing corev1.ConfigMap
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &existing); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !ownedByImages(existing, name) {
		return nil
	}
	if err := c.Delete(ctx, &existing); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func caConfigMap(namespace, name, pem string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    caLabels(name),
		},
		Data: map[string]string{AdditionalCAKey: pem},
	}
}

func caLabels(name string) map[string]string {
	return map[string]string{
		commonv1.LabelKind: "ConfigMap",
		commonv1.LabelName: name,
	}
}

func ownedByImages(cm corev1.ConfigMap, name string) bool {
	for key, value := range caLabels(name) {
		if cm.Labels[key] != value {
			return false
		}
	}
	return true
}

func syncAdditionalCA(ctx context.Context, c client.Client, namespace, pem string) (string, error) {
	if pem == "" {
		return "", RemoveAdditionalCA(ctx, c, namespace)
	}
	err := ApplyAdditionalCA(ctx, c, namespace, pem)
	if errors.Is(err, ErrForeignConfigMap) {
		return err.Error(), nil
	}
	return "", err
}
