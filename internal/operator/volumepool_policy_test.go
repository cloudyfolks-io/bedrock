package operator

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestOnlyTheOperatorDeletesAVolumePool(t *testing.T) {
	c, cfg := startTestEnvWithCRDs(t, filepath.Join("..", "..", "test", "crds", "rook", "1.21", "cephblockpools.ceph.rook.io.yaml"))
	ctx := context.Background()
	as := rest.CopyConfig(cfg)
	as.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:bedrock-system:bedrock-operator", Groups: []string{"system:masters"}}
	operator, err := client.New(as, client.Options{Scheme: c.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	applyManifest(t, ctx, c, filepath.Join("..", "..", "manifests", "90-bedrock", "volume-pool-policy.yaml"))
	createValid(t, c, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: storageNamespace}})
	pool := volumePoolObject(volumePool{Name: "bedrock-ec-2-2"}, "", 3)
	other := pool.DeepCopy()
	other.SetName("by-hand")
	other.SetLabels(nil)
	createValid(t, c, pool)
	createValid(t, c, other)

	// The API server takes a moment to enforce a new policy.
	waitFor(t, func() bool { return apierrors.IsForbidden(c.Delete(ctx, pool.DeepCopy(), client.DryRunAll)) })
	if err := c.Delete(ctx, pool.DeepCopy()); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "delete its volume types instead") {
		t.Errorf("an admin deletes the pool of a volume type: %v", err)
	}
	if err := c.Delete(ctx, other); err != nil {
		t.Errorf("an admin deletes another pool: %v", err)
	}
	if err := operator.Delete(ctx, pool); err != nil {
		t.Errorf("the operator deletes the pool of a volume type: %v", err)
	}
}
