package operator

import (
	"context"
	"slices"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// reasonWaitingForRook of StorageReady: there is no CephCluster yet and the
// addon rook-ceph has not rolled out its operator.
const reasonWaitingForRook = "WaitingForAddon"

// cephImage is the Ceph image for the CephCluster. Ceph never moves before
// Rook: the image of a version is used once the addon rook-ceph recorded, for
// this release, that its operator has taken over. Until then the live
// CephCluster keeps its image, and without one there is none ("").
func cephImage(ctx context.Context, c client.Reader, bundle release.Bundle) (string, error) {
	var addon platformv1.Addon
	if err := c.Get(ctx, client.ObjectKey{Name: addons.Rook}, &addon); client.IgnoreNotFound(err) != nil {
		return "", err
	}
	if addon.Status.ReleaseVersion == bundle.Spec.Version && addon.Status.AppliedVersion != "" {
		listed := bundle.AddonVersions(addons.Rook)
		i := slices.IndexFunc(listed, func(v platformv1.ReleaseAddonVersion) bool { return v.Version == addon.Status.AppliedVersion })
		if i >= 0 {
			rook, err := addons.RookPart(listed[i])
			return rook.Image, err
		}
	}
	cluster := &unstructured.Unstructured{}
	cluster.SetGroupVersionKind(cephClusterGVK)
	err := c.Get(ctx, client.ObjectKey{Namespace: storageNamespace, Name: storageNamespace}, cluster)
	if meta.IsNoMatchError(err) || client.IgnoreNotFound(err) == nil {
		image, _, _ := unstructured.NestedString(cluster.Object, "spec", "cephVersion", "image")
		return image, nil
	}
	return "", err
}

func waitingForRook() (string, string) {
	return reasonWaitingForRook, "waiting for the addon " + addons.Rook + " to roll out its operator; see kubectl get addon " + addons.Rook
}
