package operator

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

func TestPlatformAddonsCanBeNeitherDisabledNorDeleted(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	applyManifest(t, ctx, c, filepath.Join("..", "..", "manifests", "90-bedrock", "addon-policy.yaml"))

	for _, name := range []string{"rook-ceph", "kubevirt", "monitoring"} {
		disabled := name + " is part of the platform and cannot be disabled"
		createInvalid(t, c, &platformv1.Addon{ObjectMeta: metav1.ObjectMeta{Name: name}}, disabled)

		addon := &platformv1.Addon{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: platformv1.AddonSpec{Enabled: true}}
		createValid(t, c, addon)
		off := addon.DeepCopy()
		off.Spec.Enabled = false
		updateInvalid(t, c, off, disabled)

		// The API server takes a moment to enforce a new policy.
		deadline := time.Now().Add(30 * time.Second)
		for {
			err := c.Delete(ctx, addon.DeepCopy(), client.DryRunAll)
			if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) {
				break
			}
			if err != nil || time.Now().After(deadline) {
				t.Fatalf("%s could be deleted: %v", name, err)
			}
			time.Sleep(200 * time.Millisecond)
		}
		if err := c.Delete(ctx, addon); (!apierrors.IsInvalid(err) && !apierrors.IsForbidden(err)) || !strings.Contains(err.Error(), name+" is part of the platform and cannot be deleted") {
			t.Fatalf("delete %s: %v", name, err)
		}
	}

	other := &platformv1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "loki"}}
	createValid(t, c, other)
	if err := c.Delete(ctx, other); err != nil {
		t.Fatalf("another addon must stay deletable: %v", err)
	}
}
