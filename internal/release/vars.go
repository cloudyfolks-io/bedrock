package release

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

const (
	VarMasterIPs = "BEDROCK_MASTER_IPS"
	VarVIP       = "BEDROCK_VIP"
)

func Vars(ctx context.Context, c client.Reader, vip string) (map[string]string, error) {
	masters, err := MasterNodes(ctx, c)
	if err != nil {
		return nil, err
	}
	vars := map[string]string{VarVIP: vip}
	if len(masters) > 0 {
		vars = WithMasters(vars, masters)
	}
	controllers, err := ControlPlaneNodes(ctx, c)
	if err != nil {
		return nil, err
	}
	if controllers > 0 {
		vars[VarControlReplicas] = strconv.Itoa(ControlReplicas(controllers))
	}
	values, err := settingValues(ctx, c)
	if err != nil {
		return nil, err
	}
	dns, err := dnsVars(ctx, c)
	if err != nil {
		return nil, err
	}
	networks, err := ClusterNetworks(ctx, c)
	if err != nil {
		return nil, err
	}
	maps.Copy(vars, SettingVars(values, vip, networks))
	maps.Copy(vars, dns)
	return WithNetworks(vars, networks), nil
}

// ClusterVars are the variables an existing cluster renders a release with.
// The operator and the agent use the same, so nothing flips between them.
func ClusterVars(ctx context.Context, c client.Reader, cluster platformv1.Cluster) (map[string]string, error) {
	vars, err := Vars(ctx, c, cluster.Spec.API.VIP)
	if err != nil {
		return nil, err
	}
	return WithPodMTU(vars, cluster.Spec.PodMTU), nil
}

func WaitVars(ctx context.Context, c client.Client, vip string, interval time.Duration) (map[string]string, error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	lastErr := fmt.Errorf("no master node registered yet")
	for {
		vars, err := Vars(ctx, c, vip)
		if err != nil {
			lastErr = err
		} else if vars[VarMasterIPs] != "" {
			return vars, nil
		}
		select {
		case <-ctx.Done():
			return nil, lastErr
		case <-ticker.C:
		}
	}
}
