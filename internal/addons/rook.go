package addons

import (
	"context"
	"fmt"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

const (
	cephNamespace = "rook-ceph"
	// Rook labels the Deployments of its daemons with these.
	rookClusterLabel = "rook_cluster"
	rookVersionLabel = "rook-version"
	cephVersionLabel = "ceph-version"
)

var cephClusterGVK = schema.GroupVersionKind{Group: "ceph.rook.io", Version: "v1", Kind: "CephCluster"}

func rookDefinition() Definition {
	return Definition{Name: Rook, Required: true, BlocksMaintenance: true, Start: cephHealthy, Applied: rookApplied, Upgraded: cephUpgraded}
}

// RookPart is the Rook operator of a version of the addon rook-ceph. Its
// image is the Ceph image of that version.
func RookPart(version platformv1.ReleaseAddonVersion) (platformv1.ReleaseComponent, error) {
	i := slices.IndexFunc(version.Parts, func(part platformv1.ReleaseComponent) bool { return part.Name == "rook" })
	if i < 0 {
		return platformv1.ReleaseComponent{}, fmt.Errorf("version %s of %s has no part rook", version.Version, Rook)
	}
	return version.Parts[i], nil
}

// cephCluster reads the CephCluster. A cluster without devices has none.
func cephCluster(ctx context.Context, c client.Reader) (*unstructured.Unstructured, error) {
	cluster := &unstructured.Unstructured{}
	cluster.SetGroupVersionKind(cephClusterGVK)
	err := c.Get(ctx, client.ObjectKey{Namespace: cephNamespace, Name: cephNamespace}, cluster)
	if meta.IsNoMatchError(err) || client.IgnoreNotFound(err) == nil && err != nil {
		return nil, nil
	}
	return cluster, err
}

func rookDaemons(ctx context.Context, c client.Reader) ([]appsv1.Deployment, error) {
	var deployments appsv1.DeploymentList
	err := c.List(ctx, &deployments, client.InNamespace(cephNamespace), client.MatchingLabels{rookClusterLabel: cephNamespace})
	return deployments.Items, err
}

func cephVersions(daemons []appsv1.Deployment) []string {
	var versions []string
	for _, daemon := range daemons {
		if version := daemon.Labels[cephVersionLabel]; version != "" {
			versions = append(versions, version)
		}
	}
	slices.Sort(versions)
	return slices.Compact(versions)
}

func oneCephVersion(daemons []appsv1.Deployment) (bool, string) {
	if versions := cephVersions(daemons); len(versions) > 1 {
		return false, "the daemons run the Ceph versions " + strings.Join(versions, " and ")
	}
	return true, ""
}

// cephHealthy is the health that a change of the Rook version waits for.
func cephHealthy(ctx context.Context, c client.Reader) (bool, string, error) {
	cluster, err := cephCluster(ctx, c)
	if err != nil || cluster == nil {
		return err == nil, "", err
	}
	var platform platformv1.Cluster
	if err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &platform); err != nil {
		return false, "", err
	}
	if !meta.IsStatusConditionTrue(platform.Status.Conditions, platformv1.ConditionStorageReady) {
		message := "waiting for StorageReady"
		if condition := meta.FindStatusCondition(platform.Status.Conditions, platformv1.ConditionStorageReady); condition != nil {
			message += ": " + condition.Message
		}
		return false, message, nil
	}
	daemons, err := rookDaemons(ctx, c)
	if err != nil {
		return false, "", err
	}
	ok, message := oneCephVersion(daemons)
	return ok, message, nil
}

// rookApplied says that the operator of the version has taken over every
// daemon. Ceph does not move to the image of the version before that.
func rookApplied(ctx context.Context, c client.Reader, version platformv1.ReleaseAddonVersion) (bool, string, error) {
	rook, err := RookPart(version)
	if err != nil {
		return false, "", err
	}
	daemons, err := rookDaemons(ctx, c)
	if err != nil {
		return false, "", err
	}
	want := "v" + rook.Version
	var behind []appsv1.Deployment
	for _, daemon := range daemons {
		if daemon.Labels[rookVersionLabel] != want {
			behind = append(behind, daemon)
		}
	}
	if len(behind) == 0 {
		return true, "", nil
	}
	cluster, err := cephCluster(ctx, c)
	if err != nil {
		return false, "", err
	}
	message := fmt.Sprintf("waiting for Rook %s to update %s", want, daemonNames(behind))
	if left := leftOSDs(cluster, behind); len(left) > 0 {
		message += fmt.Sprintf("; Rook never updates %s, their host is not in the CephCluster: see docs/addons.md#an-osd-that-rook-left-behind", daemonNames(left))
	}
	return false, message, nil
}

func daemonNames(daemons []appsv1.Deployment) string {
	var names []string
	for _, daemon := range daemons {
		names = append(names, daemon.Name)
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

// leftOSDs are the OSDs of a host that left the storage spec. Rook keeps them
// and does not update them.
func leftOSDs(cluster *unstructured.Unstructured, daemons []appsv1.Deployment) []appsv1.Deployment {
	if cluster == nil {
		return nil
	}
	nodes, _, _ := unstructured.NestedSlice(cluster.Object, "spec", "storage", "nodes")
	listed := map[any]bool{}
	for _, node := range nodes {
		fields, _ := node.(map[string]any)
		listed[fields["name"]] = true
	}
	var left []appsv1.Deployment
	for _, daemon := range daemons {
		if daemon.Labels["app"] == "rook-ceph-osd" && !listed[daemon.Spec.Template.Spec.NodeSelector[corev1.LabelHostname]] {
			left = append(left, daemon)
		}
	}
	return left
}

// cephUpgraded says that every daemon runs the Ceph image of the version and
// that Ceph is healthy. Rook writes status.version before it updates the
// daemons, so their labels are compared with it.
func cephUpgraded(ctx context.Context, c client.Reader, version platformv1.ReleaseAddonVersion) (bool, string, error) {
	rook, err := RookPart(version)
	if err != nil {
		return false, "", err
	}
	cluster, err := cephCluster(ctx, c)
	if err != nil || cluster == nil {
		return err == nil, "", err
	}
	phase, _, _ := unstructured.NestedString(cluster.Object, "status", "phase")
	health, _, _ := unstructured.NestedString(cluster.Object, "status", "ceph", "health")
	image, _, _ := unstructured.NestedString(cluster.Object, "status", "version", "image")
	number, _, _ := unstructured.NestedString(cluster.Object, "status", "version", "version")
	if phase != "Ready" || health != "HEALTH_OK" || image != rook.Image {
		return false, fmt.Sprintf("waiting for Ceph on %s: phase %q, health %q, image %q", rook.Image, phase, health, image), nil
	}
	daemons, err := rookDaemons(ctx, c)
	if err != nil {
		return false, "", err
	}
	running := cephVersions(daemons)
	if slices.ContainsFunc(running, func(v string) bool { return v != number }) {
		return false, fmt.Sprintf("waiting for the daemons to run Ceph %s, they run %s", number, strings.Join(running, " and ")), nil
	}
	return true, "", nil
}
