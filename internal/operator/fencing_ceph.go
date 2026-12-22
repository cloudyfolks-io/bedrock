package operator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

// blocklistExpire is ten years in seconds. The default expiry of a Ceph
// blocklist entry is one hour; a fence lasts until the host is back.
const blocklistExpire = "315360000"

// errCephOperatorMoving is returned while the only rook-ceph-operator pod
// sits on the fenced host and Kubernetes starts a new one.
var errCephOperatorMoving = errors.New("the rook-ceph-operator pod ran on the fenced host and is restarting on another host")

// fenceCeph runs ceph commands for the fencing. It never uses a
// rook-ceph-operator pod on the target host, which cannot answer.
type fenceCeph struct {
	client client.Client
	exec   execFunc
	target string
}

func cephPresent(ctx context.Context, c client.Client) (bool, error) {
	var clusters unstructured.UnstructuredList
	clusters.SetGroupVersionKind(cephClusterGVK.GroupVersion().WithKind(cephClusterGVK.Kind + "List"))
	err := c.List(ctx, &clusters, client.InNamespace(storageNamespace))
	if meta.IsNoMatchError(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return len(clusters.Items) > 0, nil
}

// pod picks a running rook-ceph-operator pod on a Ready Node other than
// the target. With forceAway, a pod on the target is force-deleted so
// that Kubernetes starts it elsewhere; only a confirmed fence may do that.
func (f fenceCeph) pod(ctx context.Context, forceAway bool) (string, error) {
	var pods corev1.PodList
	if err := f.client.List(ctx, &pods, client.InNamespace(storageNamespace), client.MatchingLabels{"app": rookOperatorContainer}); err != nil {
		return "", err
	}
	var stuck []corev1.Pod
	for _, pod := range pods.Items {
		if pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil {
			if pod.Spec.NodeName == f.target {
				stuck = append(stuck, pod)
			}
			continue
		}
		if pod.Spec.NodeName == f.target {
			stuck = append(stuck, pod)
			continue
		}
		var node corev1.Node
		if err := f.client.Get(ctx, client.ObjectKey{Name: pod.Spec.NodeName}, &node); err != nil || !nodeReady(node) {
			continue
		}
		return pod.Name, nil
	}
	if len(stuck) == 0 {
		return "", fmt.Errorf("no running rook-ceph-operator pod in %s", storageNamespace)
	}
	if !forceAway {
		return "", fmt.Errorf("the only rook-ceph-operator pod runs on %s", f.target)
	}
	for _, pod := range stuck {
		if err := client.IgnoreNotFound(f.client.Delete(ctx, &pod, client.GracePeriodSeconds(0))); err != nil {
			return "", err
		}
	}
	return "", errCephOperatorMoving
}

func (f fenceCeph) run(ctx context.Context, forceAway bool, args ...string) ([]byte, error) {
	pod, err := f.pod(ctx, forceAway)
	if err != nil {
		return nil, err
	}
	command := append(append([]string{"ceph"}, args...), "--connect-timeout=10", rookConfFlag)
	return f.exec(ctx, storageNamespace, pod, rookOperatorContainer, command)
}

func (f fenceCeph) blocklisted(ctx context.Context, forceAway bool) ([]string, error) {
	raw, err := f.run(ctx, forceAway, "osd", "blocklist", "ls", "--format", "json")
	if err != nil {
		return nil, err
	}
	return parseBlocklist(raw)
}

// blocklist adds the addresses to the OSD blocklist and checks that Ceph
// lists every one of them.
func (f fenceCeph) blocklist(ctx context.Context, addresses []string) error {
	listed, err := f.blocklisted(ctx, true)
	if err != nil {
		return err
	}
	for _, address := range addresses {
		if slices.Contains(listed, address) {
			continue
		}
		if _, err := f.run(ctx, true, "osd", "blocklist", "add", address, blocklistExpire); err != nil {
			return err
		}
	}
	listed, err = f.blocklisted(ctx, true)
	if err != nil {
		return err
	}
	var missing []string
	for _, address := range addresses {
		if !slices.Contains(listed, address) {
			missing = append(missing, address)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("ceph does not list %s in the OSD blocklist", strings.Join(missing, ", "))
	}
	return nil
}

// unblocklist removes the addresses again and checks that they are gone.
func (f fenceCeph) unblocklist(ctx context.Context, addresses []string) error {
	listed, err := f.blocklisted(ctx, false)
	if err != nil {
		return err
	}
	for _, address := range addresses {
		if !slices.Contains(listed, address) {
			continue
		}
		if _, err := f.run(ctx, false, "osd", "blocklist", "rm", address); err != nil {
			return err
		}
	}
	listed, err = f.blocklisted(ctx, false)
	if err != nil {
		return err
	}
	for _, address := range addresses {
		if slices.Contains(listed, address) {
			return fmt.Errorf("ceph still lists %s in the OSD blocklist", address)
		}
	}
	return nil
}

// liveness reads what Ceph knows about the target: its OSDs that are up,
// its monitors and the quorum.
func (f fenceCeph) liveness(ctx context.Context, host platformv1.Host, node *corev1.Node) (*storageLiveness, error) {
	rawTree, err := f.run(ctx, false, "osd", "tree", "--format", "json")
	if err != nil {
		return nil, err
	}
	tree, err := parseCrushTree(rawTree)
	if err != nil {
		return nil, err
	}
	rawStatus, err := f.run(ctx, false, "status", "--format", "json")
	if err != nil {
		return nil, err
	}
	quorum, count, err := parseQuorum(rawStatus)
	if err != nil {
		return nil, err
	}
	target := targetOf(host.Name, &host, node)
	out := &storageLiveness{Quorum: quorum, MonmapCount: count}
	for _, osd := range tree.osds(target.CrushHost) {
		if osd.Up {
			out.OSDsUp = append(out.OSDsUp, osd.ID)
		}
	}
	mons, err := monsOn(ctx, f.client, target)
	if err != nil {
		return nil, err
	}
	for _, mon := range mons {
		name := mon.Labels["ceph_daemon_id"]
		if name == "" {
			name = strings.TrimPrefix(mon.Name, rookMonApp+"-")
		}
		out.Mons = append(out.Mons, name)
	}
	return out, nil
}
