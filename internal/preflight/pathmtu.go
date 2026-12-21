package preflight

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/cloudyfolks-io/bedrock/internal/host"
)

const (
	// ipv4ICMPHeaders is the IPv4 and ICMP header size: a ping payload of
	// MTU - 28 bytes fills the MTU exactly.
	ipv4ICMPHeaders = 28
	pathMTUDoc      = "docs/network-reference.md#path-mtu-check"
)

// pathMTUCheck sends a ping with "don't fragment" at the MTU of the
// management interface to target, out of that interface. A switch port or
// link with a smaller MTU drops large packets without an error: small
// packets (etcd heartbeats, ping) work, Geneve packets of Ceph and of large
// transfers are lost. The check is fatal when a small ping passes and the
// full-size one does not; it only warns when it cannot probe the path.
func pathMTUCheck(ctx context.Context, e host.Exec, iface, target string) Result {
	const name = "path-mtu"
	warn := func(format string, args ...any) Result {
		return Result{Name: name, Message: fmt.Sprintf(format, args...)}
	}
	if iface == "" || target == "" {
		return warn("no target to probe the path MTU of the management interface %s; check it with ping -M do (%s)", iface, pathMTUDoc)
	}
	mtu, err := interfaceMTU(ctx, e, iface)
	if err != nil {
		return warn("cannot read the MTU of %s: %v", iface, err)
	}
	if _, err := e.Run(ctx, "ping", "-c", "1", "-W", "1", "-I", iface, target); err != nil {
		return warn("%s does not answer ping on %s, the path MTU is not checked; check it with ping -M do -s %d (%s)", target, iface, mtu-ipv4ICMPHeaders, pathMTUDoc)
	}
	size := strconv.Itoa(mtu - ipv4ICMPHeaders)
	if _, err := e.Run(ctx, "ping", "-M", "do", "-s", size, "-c", "3", "-W", "1", "-I", iface, target); err != nil {
		return Result{Name: name, Fatal: true, Message: fmt.Sprintf(
			"the path from %s to %s does not carry the MTU %d of the interface: a %d-byte ping with don't-fragment got no answer, a small ping did. A switch port, VLAN or link on the path has a smaller MTU; large Geneve packets (Ceph, migrations) would be lost without an error. Give every switch port and VLAN the same MTU (9216 for a host MTU of 9000), or lower the MTU of %s, then run again (%s)",
			iface, target, mtu, mtu, iface, pathMTUDoc)}
	}
	return Result{Name: name, Fatal: true, OK: true}
}

func interfaceMTU(ctx context.Context, e host.Exec, iface string) (int, error) {
	out, err := e.Run(ctx, "ip", "-json", "link", "show", "dev", iface)
	if err != nil {
		return 0, err
	}
	var links []struct {
		MTU int `json:"mtu"`
	}
	if err := json.Unmarshal([]byte(out), &links); err != nil || len(links) == 0 || links[0].MTU < 576 {
		return 0, fmt.Errorf("no MTU in the output of ip link")
	}
	return links[0].MTU, nil
}

// managementGateway returns the gateway of the default route on the
// management interface, empty when the default route is elsewhere.
func managementGateway(ctx context.Context, e host.Exec, iface string) string {
	out, err := e.Run(ctx, "ip", "-json", "route", "show", "default", "dev", iface)
	if err != nil {
		return ""
	}
	var routes []struct {
		Gateway string `json:"gateway"`
	}
	if json.Unmarshal([]byte(out), &routes) != nil || len(routes) == 0 {
		return ""
	}
	return routes[0].Gateway
}
