package addons

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// KubeVirt puts this label on a VM that still runs in a launcher of an older
// version.
const outdatedLauncherLabel = "kubevirt.io/outdatedLauncherImage"

// NoOutdatedLaunchers is a Start gate: KubeVirt cannot move further while a VM
// runs on an old launcher.
func NoOutdatedLaunchers(ctx context.Context, c client.Reader) (bool, string, error) {
	var instances unstructured.UnstructuredList
	instances.SetAPIVersion("kubevirt.io/v1")
	instances.SetKind("VirtualMachineInstanceList")
	err := c.List(ctx, &instances, client.HasLabels{outdatedLauncherLabel})
	// Without KubeVirt there is no VM.
	if meta.IsNoMatchError(err) {
		return true, "", nil
	}
	if err != nil || len(instances.Items) == 0 {
		return err == nil, "", err
	}
	var names []string
	for _, instance := range instances.Items {
		names = append(names, instance.GetNamespace()+"/"+instance.GetName())
	}
	slices.Sort(names)
	return false, fmt.Sprintf("%d VMs run on an old launcher, restart or migrate them first: %s", len(names), strings.Join(names[:min(len(names), 10)], ", ")), nil
}
