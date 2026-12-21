package operator

import (
	"context"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const allowShutdownAnnotation = "bedrock.cloudyfolks.io/allow-shutdown"

var (
	vmiGVK = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachineInstance"}
	vmGVK  = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachine"}
)

func listKind(ctx context.Context, c client.Client, gvk schema.GroupVersionKind) ([]unstructured.Unstructured, error) {
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	err := c.List(ctx, &list)
	if meta.IsNoMatchError(err) {
		return nil, nil
	}
	return list.Items, err
}

func liveMigratable(instance unstructured.Unstructured) (bool, string) {
	conditions, _, _ := unstructured.NestedSlice(instance.Object, "status", "conditions")
	for _, item := range conditions {
		condition, _ := item.(map[string]any)
		if condition["type"] == "LiveMigratable" {
			reason, _ := condition["reason"].(string)
			return condition["status"] == "True", reason
		}
	}
	return false, "no LiveMigratable condition"
}

func allowsShutdown(vms []unstructured.Unstructured, namespace, name string) bool {
	for _, vm := range vms {
		if vm.GetNamespace() == namespace && vm.GetName() == name {
			return vm.GetAnnotations()[allowShutdownAnnotation] == "true"
		}
	}
	return false
}
