package release

import (
	"context"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/config"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

const (
	VarDNSIP               = "BEDROCK_DNS_IP"
	VarDNSForward          = "BEDROCK_DNS_FORWARD"
	VarEgressHTTPProxy     = "BEDROCK_EGRESS_HTTP_PROXY"
	VarEgressNoProxy       = "BEDROCK_EGRESS_NO_PROXY"
	VarDNS01NameserversArg = "BEDROCK_DNS01_NAMESERVERS_ARG"
	VarDNS01OnlyArg        = "BEDROCK_DNS01_ONLY_ARG"
	VarNPEnforcement       = "BEDROCK_NP_ENFORCEMENT"
	VarFabricEnableSSL     = "BEDROCK_FABRIC_ENABLE_SSL"
	VarTunnelBFDMinRx      = "BEDROCK_TUNNEL_BFD_MIN_RX"
	VarTunnelBFDMinTx      = "BEDROCK_TUNNEL_BFD_MIN_TX"
	VarTunnelBFDMult       = "BEDROCK_TUNNEL_BFD_MULT"

	NodeResolvConf = "/etc/resolv.conf"

	kubernetesServiceNamespace = "default"
	kubernetesServiceName      = "kubernetes"
	dnsOffsetFromAPIService    = 9
)

func SettingVars(values map[string]string, apiAddress string, networks config.Networks) map[string]string {
	forward := strings.TrimSpace(values["dns.upstreams"])
	if forward == "" {
		forward = NodeResolvConf
	}
	vars := map[string]string{
		VarDNSForward:          forward,
		VarEgressHTTPProxy:     values["egress.http-proxy"],
		VarEgressNoProxy:       egressNoProxy(values, apiAddress, networks),
		VarDNS01NameserversArg: "",
		VarDNS01OnlyArg:        "",
		VarNPEnforcement:       settings.OrDefault(values["network.policy-enforcement"], "network.policy-enforcement"),
		VarFabricEnableSSL:     settings.OrDefault(values["network.ovn-tls"], "network.ovn-tls"),
		// 0 keeps the OVS default of the tunnel BFD timer (Fabric controller
		// flags --tunnel-bfd-*).
		VarTunnelBFDMinRx: orZero(values["network.tunnel-bfd-receive-interval-ms"]),
		VarTunnelBFDMinTx: orZero(values["network.tunnel-bfd-transmit-interval-ms"]),
		VarTunnelBFDMult:  orZero(values["network.tunnel-bfd-detect-multiplier"]),
	}
	if nameservers := values["letsencrypt.dns01-nameservers"]; nameservers != "" {
		vars[VarDNS01NameserversArg] = "--dns01-recursive-nameservers=" + nameservers
		vars[VarDNS01OnlyArg] = "--dns01-recursive-nameservers-only=true"
	}
	return vars
}

func orZero(value string) string {
	if value = strings.TrimSpace(value); value == "" {
		return "0"
	}
	return value
}

func egressNoProxy(values map[string]string, apiAddress string, networks config.Networks) string {
	if values["egress.http-proxy"] == "" {
		return ""
	}
	return NoProxy(values["egress.no-proxy"], apiAddress, networks)
}

// NoProxy lists what a proxied client reaches directly: the pod and service
// networks of the cluster, the cluster names, the API address and the
// setting egress.no-proxy.
func NoProxy(setting, apiAddress string, networks config.Networks) string {
	entries := []string{networks.Pod, networks.Service, "cluster.local", ".cluster.local", ".svc", "localhost", "127.0.0.1", apiAddress}
	if setting != "" {
		entries = append(entries, strings.Split(setting, ",")...)
	}
	kept := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry != "" && !slices.Contains(kept, entry) {
			kept = append(kept, entry)
		}
	}
	return strings.Join(kept, ",")
}

func DNSAddress(apiServiceIP string) (string, bool) {
	addr, err := netip.ParseAddr(apiServiceIP)
	if err != nil {
		return "", false
	}
	for range dnsOffsetFromAPIService {
		addr = addr.Next()
	}
	return addr.String(), true
}

func settingValues(ctx context.Context, c client.Reader) (map[string]string, error) {
	var list platformv1.SettingList
	err := c.List(ctx, &list)
	if meta.IsNoMatchError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	values := make(map[string]string, len(list.Items))
	for _, setting := range list.Items {
		values[setting.Name] = setting.Spec.Value
	}
	return values, nil
}

func dnsVars(ctx context.Context, c client.Reader) (map[string]string, error) {
	var service corev1.Service
	err := c.Get(ctx, client.ObjectKey{Namespace: kubernetesServiceNamespace, Name: kubernetesServiceName}, &service)
	if errors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if address, ok := DNSAddress(service.Spec.ClusterIP); ok {
		return map[string]string{VarDNSIP: address}, nil
	}
	return nil, nil
}
