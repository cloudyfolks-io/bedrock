package addons

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestNoOutdatedLaunchersNamesTheVMsOnAnOldLauncher(t *testing.T) {
	c := newClient(t)
	ctx := context.Background()
	instance := func(name string, labels map[string]string) *unstructured.Unstructured {
		vmi := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"domain": map[string]any{"devices": map[string]any{}}}}}
		vmi.SetAPIVersion("kubevirt.io/v1")
		vmi.SetKind("VirtualMachineInstance")
		vmi.SetNamespace("default")
		vmi.SetName(name)
		vmi.SetLabels(labels)
		if err := c.Create(ctx, vmi); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Delete(context.Background(), vmi) })
		return vmi
	}
	instance("current", nil)
	if ok, message, err := NoOutdatedLaunchers(ctx, c); !ok || err != nil {
		t.Fatalf("ok %v %q %v", ok, message, err)
	}
	instance("old", map[string]string{"kubevirt.io/outdatedLauncherImage": ""})
	ok, message, err := NoOutdatedLaunchers(ctx, c)
	if ok || err != nil || !strings.Contains(message, "default/old") || strings.Contains(message, "current") {
		t.Fatalf("ok %v %q %v", ok, message, err)
	}
}
