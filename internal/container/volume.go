package container

import (
	"context"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var virtualMachineInstanceListGVK = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachineInstanceList"}

func MountingInstance(ctx context.Context, c client.Reader, namespace, claim string) (string, error) {
	instances, err := ListInstances(ctx, c, namespace)
	return InstanceMounting(instances, claim), err
}

func ListInstances(ctx context.Context, c client.Reader, namespace string) ([]unstructured.Unstructured, error) {
	instances := &unstructured.UnstructuredList{}
	instances.SetGroupVersionKind(virtualMachineInstanceListGVK)
	if err := c.List(ctx, instances, client.InNamespace(namespace)); err != nil {
		if meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, client.IgnoreNotFound(err)
	}
	return instances.Items, nil
}

func InstanceMounting(instances []unstructured.Unstructured, claim string) string {
	for index := range instances {
		if mountsClaim(&instances[index], claim) {
			return instances[index].GetName()
		}
	}
	return ""
}

func mountsClaim(instance *unstructured.Unstructured, claim string) bool {
	volumes, _, _ := unstructured.NestedSlice(instance.Object, "spec", "volumes")
	for _, item := range volumes {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if name, _, _ := unstructured.NestedString(entry, "persistentVolumeClaim", "claimName"); name == claim {
			return true
		}
	}
	return false
}
