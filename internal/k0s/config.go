package k0s

import (
	"fmt"

	sigyaml "sigs.k8s.io/yaml"
)

// DefaultDisabledComponents are the k0s components Bedrock does not run.
// Without the endpoint-reconciler of k0s, each kube-apiserver puts its own
// address in the kubernetes Service (the lease reconciler) instead of the API
// VIP, so in-cluster clients keep the API while the VIP moves.
// The update prober asks updates.k0sproject.io for new releases, which a site
// without internet access must not do. Autopilot updates k0s by itself, which
// only a Bedrock release does.
var DefaultDisabledComponents = []string{"konnectivity-server", "metrics-server", "helm", "coredns", "endpoint-reconciler", "autopilot", "update-prober"}

type Config struct {
	VIP string
	// Address is the address of the host on the management network: the
	// API server and etcd advertise it. Without it k0s takes the first
	// address of the first interface, which on a host with another network
	// (an out-of-band or provisioning NIC) is not the management network.
	Address      string
	SANs         []string
	PodCIDR      string
	ServiceCIDR  string
	APIExtraArgs map[string]string

	NodePortAddresses []string
}

func RenderConfig(c Config) ([]byte, error) {
	doc := map[string]any{
		"apiVersion": "k0s.k0sproject.io/v1beta1",
		"kind":       "ClusterConfig",
		"metadata":   map[string]any{"name": "k0s"},
		"spec": map[string]any{
			"api": map[string]any{
				"externalAddress": c.VIP,
				"sans":            c.SANs,
				"extraArgs":       apiExtraArgs(c.APIExtraArgs),
			},
			"network": map[string]any{
				"provider":               "custom",
				"podCIDR":                c.PodCIDR,
				"serviceCIDR":            c.ServiceCIDR,
				"nodeLocalLoadBalancing": map[string]any{"enabled": false},
			},
			"controllerManager": map[string]any{
				"extraArgs": map[string]any{
					"node-monitor-grace-period": "20s",
					"node-monitor-period":       "5s",
				},
			},
			"storage":   map[string]any{"type": "etcd"},
			"telemetry": map[string]any{"enabled": false},
		},
	}
	if c.Address != "" {
		setNodeAddress(doc, c.Address)
	}
	if len(c.NodePortAddresses) > 0 {
		doc["spec"].(map[string]any)["network"].(map[string]any)["kubeProxy"] = KubeProxy(c.NodePortAddresses)
	}
	return sigyaml.Marshal(doc)
}

func setNodeAddress(doc map[string]any, address string) {
	spec, _ := doc["spec"].(map[string]any)
	if spec == nil {
		spec = map[string]any{}
		doc["spec"] = spec
	}
	api, _ := spec["api"].(map[string]any)
	if api == nil {
		api = map[string]any{}
		spec["api"] = api
	}
	api["address"] = address
	storage, _ := spec["storage"].(map[string]any)
	if storage == nil {
		storage = map[string]any{"type": "etcd"}
		spec["storage"] = storage
	}
	etcd, _ := storage["etcd"].(map[string]any)
	if etcd == nil {
		etcd = map[string]any{}
		storage["etcd"] = etcd
	}
	etcd["peerAddress"] = address
}

// WithNodeAddress returns a k0s config with the API and etcd peer address of
// this host. A joining controller gets the config of the cluster in its token
// and sets its own address in it.
func WithNodeAddress(config []byte, address string) ([]byte, error) {
	var doc map[string]any
	if err := sigyaml.Unmarshal(config, &doc); err != nil {
		return nil, fmt.Errorf("parse k0s config: %w", err)
	}
	if doc == nil {
		return nil, fmt.Errorf("parse k0s config: empty")
	}
	setNodeAddress(doc, address)
	return sigyaml.Marshal(doc)
}

// NodeIPArg is the kubelet flag that makes the node address the address of
// the management network. Without it the kubelet takes the address that the
// host name resolves to, and Fabric then tunnels the overlay and ovn-central
// listens on that address.
func NodeIPArg(address string) string {
	return "--node-ip=" + address
}

func KubeProxy(nodePortAddresses []string) map[string]any {
	return map[string]any{
		"mode":               "iptables",
		"nodePortAddresses":  nodePortAddresses,
		"metricsBindAddress": "0.0.0.0:10249",
		"healthzBindAddress": "0.0.0.0:10256",
	}
}

func apiExtraArgs(extra map[string]string) map[string]any {
	args := map[string]any{
		"default-not-ready-toleration-seconds":   "30",
		"default-unreachable-toleration-seconds": "30",
	}
	for name, value := range extra {
		args[name] = value
	}
	return args
}

type configExtraArgs struct {
	Spec struct {
		API struct {
			ExtraArgs map[string]string `json:"extraArgs"`
		} `json:"api"`
	} `json:"spec"`
}

func APIExtraArg(config []byte, name string) (string, error) {
	var doc configExtraArgs
	if err := sigyaml.Unmarshal(config, &doc); err != nil {
		return "", fmt.Errorf("parse k0s config: %w", err)
	}
	return doc.Spec.API.ExtraArgs[name], nil
}

type configNetworks struct {
	Spec struct {
		Network struct {
			PodCIDR     string `json:"podCIDR"`
			ServiceCIDR string `json:"serviceCIDR"`
		} `json:"network"`
	} `json:"spec"`
}

// Networks returns the pod and service networks of a k0s config.
func Networks(config []byte) (pod, service string, err error) {
	var doc configNetworks
	if err := sigyaml.Unmarshal(config, &doc); err != nil {
		return "", "", fmt.Errorf("parse k0s config: %w", err)
	}
	return doc.Spec.Network.PodCIDR, doc.Spec.Network.ServiceCIDR, nil
}
