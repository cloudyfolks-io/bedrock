package registry

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
)

// usedFor is inUse for a Registry whose rules remove manifests. While the
// workloads cannot be listed, nothing is removed.
func (r *RegistryReconciler) usedFor(ctx context.Context, registry *registryv1.Registry) (map[string]bool, error) {
	if registry.Spec.Retention.RetainUntagged {
		return nil, nil
	}
	return r.inUse(ctx, registry.Namespace)
}

// inUse are the digests by which a workload of the namespace names an image.
// The repository does not matter: what is named anywhere stays.
func (r *RegistryReconciler) inUse(ctx context.Context, namespace string) (map[string]bool, error) {
	// Without a cache: retention is the only reader of all of these.
	reader := cmp.Or[client.Reader](r.State, r.Client)
	used := map[string]bool{}
	name := func(image string) {
		if _, digest, found := strings.Cut(image, "@"); found {
			used[digest] = true
		}
	}
	pod := func(spec corev1.PodSpec) {
		for _, container := range append(spec.InitContainers, spec.Containers...) {
			name(container.Image)
		}
		for _, container := range spec.EphemeralContainers {
			name(container.Image)
		}
	}
	list := func(into client.ObjectList) error {
		if err := reader.List(ctx, into, client.InNamespace(namespace)); err != nil {
			return fmt.Errorf("look for the images in use: %w", err)
		}
		return nil
	}

	var pods corev1.PodList
	if err := list(&pods); err != nil {
		return nil, err
	}
	for _, item := range pods.Items {
		pod(item.Spec)
	}
	var deployments appsv1.DeploymentList
	if err := list(&deployments); err != nil {
		return nil, err
	}
	for _, item := range deployments.Items {
		pod(item.Spec.Template.Spec)
	}
	var containers computev1.ContainerList
	if err := list(&containers); err != nil {
		return nil, err
	}
	for _, item := range containers.Items {
		name(item.Spec.Image)
	}
	var images computev1.ImageList
	if err := list(&images); err != nil {
		return nil, err
	}
	for _, item := range images.Items {
		if source := item.Spec.Source.Registry; source != nil {
			name(source.Image)
		}
	}
	machines := &unstructured.UnstructuredList{}
	machines.SetAPIVersion("kubevirt.io/v1")
	machines.SetKind("VirtualMachineList")
	// A cluster without KubeVirt has no virtual machine.
	if err := list(machines); err != nil && !meta.IsNoMatchError(err) {
		return nil, err
	}
	for _, item := range machines.Items {
		volumes, _, _ := unstructured.NestedSlice(item.Object, "spec", "template", "spec", "volumes")
		for _, volume := range volumes {
			if volume, ok := volume.(map[string]any); ok {
				image, _, _ := unstructured.NestedString(volume, "containerDisk", "image")
				name(image)
			}
		}
	}
	return used, nil
}
