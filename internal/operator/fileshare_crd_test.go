package operator

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
)

func fileShare(name string, sizeGi int32) *storagev1.FileShare {
	return &storagev1.FileShare{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       storagev1.FileShareSpec{SizeGi: sizeGi},
	}
}

func TestFileShareValidation(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()

	// 36 characters: the longest tag of a virtiofs mount.
	share := fileShare(strings.Repeat("a", 36), 2)
	createValid(t, c, share)
	share.Status.Phase = "Available"
	share.Status.ActualSizeGi = 2
	if err := c.Status().Update(ctx, share); err != nil {
		t.Fatalf("status must be writable through the status subresource: %v", err)
	}

	createInvalid(t, c, fileShare(strings.Repeat("a", 37), 1), "the name must have at most 36 characters")
	createInvalid(t, c, fileShare("team.data", 1), "the name must be a DNS label")
	createInvalid(t, c, fileShare("empty", 0), "spec.sizeGi")

	var fresh storagev1.FileShare
	if err := c.Get(ctx, client.ObjectKeyFromObject(share), &fresh); err != nil {
		t.Fatal(err)
	}
	fresh.Spec.SizeGi = 1
	updateInvalid(t, c, &fresh, "sizeGi can only grow")
	fresh.Spec.SizeGi = 3
	if err := c.Update(ctx, &fresh); err != nil {
		t.Fatalf("a share must grow: %v", err)
	}
}
