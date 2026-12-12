package k0s

import (
	"fmt"

	sigyaml "sigs.k8s.io/yaml"
)

var DefaultDisabledComponents = []string{"konnectivity-server", "metrics-server", "helm", "coredns"}

type Config struct {
	VIP          string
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
	if len(c.NodePortAddresses) > 0 {
		doc["spec"].(map[string]any)["network"].(map[string]any)["kubeProxy"] = KubeProxy(c.NodePortAddresses)
	}
	return sigyaml.Marshal(doc)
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
