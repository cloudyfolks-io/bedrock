package operator

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

func TestRookCephCanBeNeitherDisabledNorDeleted(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	applyManifest(t, ctx, c, filepath.Join("..", "..", "manifests", "90-bedrock", "addon-policy.yaml"))

	createInvalid(t, c, &platformv1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph"}}, "rook-ceph is part of the platform and cannot be disabled")

	rook := &platformv1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph"}, Spec: platformv1.AddonSpec{Enabled: true}}
	createValid(t, c, rook)
	off := rook.DeepCopy()
	off.Spec.Enabled = false
	updateInvalid(t, c, off, "rook-ceph is part of the platform and cannot be disabled")

	// The API server takes a moment to enforce a new policy.
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := c.Delete(ctx, rook.DeepCopy(), client.DryRunAll)
		if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) {
			break
		}
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("rook-ceph could be deleted: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err := c.Delete(ctx, rook); !apierrors.IsInvalid(err) && !apierrors.IsForbidden(err) {
		t.Fatalf("delete: %v", err)
	}

	other := &platformv1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "loki"}}
	createValid(t, c, other)
	if err := c.Delete(ctx, other); err != nil {
		t.Fatalf("another addon must stay deletable: %v", err)
	}
}
