package release

import (
	"context"
	"maps"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/config"
)

// The cluster networks in the release: the Fabric values and the network
// policies that admit the node addresses of the join network.
const (
	VarPodCIDR     = "BEDROCK_POD_CIDR"
	VarPodGateway  = "BEDROCK_POD_GATEWAY"
	VarServiceCIDR = "BEDROCK_SERVICE_CIDR"
	VarJoinCIDR    = "BEDROCK_JOIN_CIDR"
)

// WithNetworks sets the variables of the cluster networks.
func WithNetworks(vars map[string]string, networks config.Networks) map[string]string {
	out := make(map[string]string, len(vars)+4)
	maps.Copy(out, vars)
	out[VarPodCIDR] = networks.Pod
	out[VarPodGateway] = networks.PodGateway()
	out[VarServiceCIDR] = networks.Service
	out[VarJoinCIDR] = networks.Join
	return out
}

// ClusterNetworks reads the networks recorded in the Cluster. Before init
// creates the Cluster, and on a cluster that never recorded them, they are
// the defaults; init sets its own networks with WithNetworks.
func ClusterNetworks(ctx context.Context, c client.Reader) (config.Networks, error) {
	var cluster platformv1.Cluster
	err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster)
	if errors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return config.DefaultNetworks(), nil
	}
	if err != nil {
		return config.Networks{}, err
	}
	return config.ClusterNetworksOf(cluster.Spec), nil
}
