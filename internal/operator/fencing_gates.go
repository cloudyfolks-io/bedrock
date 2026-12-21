package operator

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

const (
	// OutOfServiceTaintKey is the Kubernetes non-graceful node shutdown
	// taint. With it on a Node that is not Ready, Kubernetes force-deletes
	// the pods and detaches the volumes of the Node.
	OutOfServiceTaintKey   = "node.kubernetes.io/out-of-service"
	outOfServiceTaintValue = "nodeshutdown"

	fabricJoinAddressAnnotation = "fabric.cloudyfolks.io/ip_address"

	fenceSkew         = 30 * time.Second
	requestedLeaseAge = time.Minute
	// kubeletSilentAge is how long the kubelet must miss its lease before
	// a not Ready Node is suspected: the node lifecycle controller's
	// 40 s grace, four renewals of the kubelet.
	kubeletSilentAge    = 40 * time.Second
	recoveredLeaseAge   = time.Minute
	defaultFenceGrace   = 5 * time.Minute
	minimumNodesToFence = 2

	reasonIdentityMismatch    = "IdentityMismatch"
	reasonPowerOffMismatch    = "PowerOffMismatch"
	reasonUnsupportedProtocol = "UnsupportedProtocol"
)

type fenceSettings struct {
	Automatic    bool
	Grace        time.Duration
	MaxUnhealthy int
}

func parseFenceSettings(values map[string]string) fenceSettings {
	out := fenceSettings{Automatic: true, Grace: defaultFenceGrace, MaxUnhealthy: 1}
	if automatic, err := strconv.ParseBool(values[settings.FencingAutomatic]); err == nil {
		out.Automatic = automatic
	}
	if grace, err := time.ParseDuration(values[settings.FencingGracePeriod]); err == nil && grace >= time.Minute {
		out.Grace = grace
	}
	if limit, err := strconv.Atoi(values[settings.FencingMaxUnhealthyHosts]); err == nil && limit >= 1 {
		out.MaxUnhealthy = limit
	}
	return out
}

// fenceInput is what the fencing decisions read about one host.
type fenceInput struct {
	Now       time.Time
	Host      v1alpha1.Host
	Node      *corev1.Node
	Lease     *coordinationv1.Lease
	Hosts     []v1alpha1.Host
	Nodes     []corev1.Node
	Settings  fenceSettings
	Upgrading bool
}

// storageLiveness is what Ceph says about the target host. A nil value
// means the cluster has no Ceph.
type storageLiveness struct {
	OSDsUp      []int
	Mons        []string
	Quorum      []string
	MonmapCount int
}

func nodeReadySince(node *corev1.Node) (bool, time.Time) {
	if node == nil {
		return false, time.Time{}
	}
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue, condition.LastTransitionTime.Time
		}
	}
	return false, node.CreationTimestamp.Time
}

func leaseRenewedAt(lease *coordinationv1.Lease) time.Time {
	if lease == nil || lease.Spec.RenewTime == nil {
		return time.Time{}
	}
	return lease.Spec.RenewTime.Time
}

// staleFor tells whether the time is at least age before now. A zero time
// counts as stale.
func staleFor(now, at time.Time, age time.Duration) (bool, time.Duration) {
	if at.IsZero() {
		return true, 0
	}
	elapsed := now.Sub(at)
	if elapsed >= age {
		return true, 0
	}
	return false, age - elapsed
}

// kubeletSilent tells whether the kubelet of a not Ready Node stopped
// renewing its lease for kubeletSilentAge, and else how long until it would
// count. A Node whose kubelet still renews is not suspected: a host that
// joins and waits for its network or its images, or a kubelet that reports
// NotReady itself, is alive. A Node without a lease counts from its creation.
func kubeletSilent(in fenceInput) (bool, time.Duration) {
	at := leaseRenewedAt(in.Lease)
	if at.IsZero() && in.Node != nil {
		at = in.Node.CreationTimestamp.Time
	}
	return staleFor(in.Now, at, kubeletSilentAge)
}

// deadFor tells whether the host is dead: the Node is not Ready, and the
// Node lease and the agent report are stale, each for the grace period.
// When it is not yet dead, wait is the time until it could be.
func deadFor(in fenceInput, grace time.Duration) (dead bool, why string, wait time.Duration) {
	ready, since := nodeReadySince(in.Node)
	if in.Node == nil || ready {
		return false, "the Node is Ready", 0
	}
	checks := []struct {
		what string
		at   time.Time
	}{
		{"the Node is not Ready", since},
		{"the Node lease is not renewed", leaseRenewedAt(in.Lease)},
	}
	if reported := in.Host.Status.ReportedAt; reported != nil {
		checks = append(checks, struct {
			what string
			at   time.Time
		}{"the agent does not report", reported.Time})
	}
	var longest time.Duration
	for _, check := range checks {
		if stale, left := staleFor(in.Now, check.at, grace); !stale {
			if left > longest {
				longest = left
			}
			why = fmt.Sprintf("%s for %s yet", check.what, grace)
		}
	}
	if longest > 0 {
		return false, why, longest
	}
	return true, fmt.Sprintf("the Node is not Ready, its lease and the agent report are older than %s", grace), 0
}

func fencePhase(host v1alpha1.Host) string {
	if host.Status.Fencing == nil {
		return ""
	}
	return host.Status.Fencing.Phase
}

func hostByName(hosts []v1alpha1.Host, name string) (v1alpha1.Host, bool) {
	for _, host := range hosts {
		if host.Name == name {
			return host, true
		}
	}
	return v1alpha1.Host{}, false
}

// unhealthyHosts lists the Nodes that are not Ready, apart from the ones
// that are fenced already.
func unhealthyHosts(in fenceInput) []string {
	var out []string
	for _, node := range in.Nodes {
		if nodeReady(node) {
			continue
		}
		if host, ok := hostByName(in.Hosts, node.Name); ok && node.Name != in.Host.Name {
			switch fencePhase(host) {
			case v1alpha1.FencePhaseFenced, v1alpha1.FencePhaseRecovering:
				continue
			}
		}
		out = append(out, node.Name)
	}
	slices.Sort(out)
	return out
}

func otherReadyNodes(in fenceInput) int {
	count := 0
	for _, node := range in.Nodes {
		if node.Name != in.Host.Name && nodeReady(node) {
			count++
		}
	}
	return count
}

// basicProblems apply to every fence, also to one that an admin confirmed.
func basicProblems(in fenceInput) []string {
	var problems []string
	if len(in.Nodes) < minimumNodesToFence {
		problems = append(problems, "a single-node cluster is never fenced")
	}
	if otherReadyNodes(in) == 0 {
		problems = append(problems, "no other Node is Ready to run the workloads")
	}
	if in.Node == nil {
		problems = append(problems, "the host has no Node")
	} else if nodeReady(*in.Node) {
		problems = append(problems, "the Node is Ready")
	}
	return problems
}

func bmcVerified(host v1alpha1.Host) (bool, string) {
	if host.Spec.BMC == nil {
		return false, "the host has no BMC (spec.bmc)"
	}
	condition := meta.FindStatusCondition(host.Status.Conditions, v1alpha1.ConditionBMCVerified)
	switch {
	case condition == nil:
		return false, "the BMC is not verified yet"
	case condition.ObservedGeneration != host.Generation:
		return false, "the BMC is not verified since the last change of the Host"
	case condition.Status != metav1.ConditionTrue:
		return false, fmt.Sprintf("the BMC is not verified: %s", cmpOr(condition.Message, condition.Reason))
	}
	return true, ""
}

// bmcRefused tells whether the BMC must not be used even on an admin
// request: it belongs to another machine or did not stop the host.
func bmcRefused(host v1alpha1.Host) string {
	if host.Spec.BMC == nil {
		return "the host has no BMC (spec.bmc): confirm the power-off with --confirm-powered-off"
	}
	condition := meta.FindStatusCondition(host.Status.Conditions, v1alpha1.ConditionBMCVerified)
	if condition == nil || condition.ObservedGeneration != host.Generation {
		return ""
	}
	switch condition.Reason {
	case reasonIdentityMismatch, reasonPowerOffMismatch, reasonUnsupportedProtocol:
		return "the BMC must not be used: " + cmpOr(condition.Message, condition.Reason)
	}
	return ""
}

// automaticProblems lists why the operator must not power off the host by
// itself. A dead host with one of these waits for an admin.
func automaticProblems(in fenceInput) []string {
	var problems []string
	if !in.Settings.Automatic {
		problems = append(problems, "automatic fencing is off (Setting fencing.automatic)")
	}
	if ok, why := bmcVerified(in.Host); !ok {
		problems = append(problems, why)
	}
	if unhealthy := unhealthyHosts(in); len(unhealthy) > in.Settings.MaxUnhealthy {
		problems = append(problems, fmt.Sprintf("%d hosts are not Ready (%s), more than fencing.max-unhealthy-hosts %d: a partition is possible", len(unhealthy), strings.Join(unhealthy, ", "), in.Settings.MaxUnhealthy))
	}
	return append(problems, plannedHolds(in)...)
}

// plannedHolds are the reasons for a planned outage: maintenance, a drain
// or reboot, an upgrade. Automatic fencing holds for them without an alert.
func plannedHolds(in fenceInput) []string {
	var holds []string
	switch {
	case in.Host.Spec.Maintenance:
		holds = append(holds, "the host is in maintenance")
	case in.Host.Status.Maintenance != nil:
		holds = append(holds, "the host leaves maintenance")
	}
	if in.Node != nil && in.Node.Spec.Unschedulable {
		holds = append(holds, "the Node is cordoned (a drain or a reboot)")
	}
	if in.Upgrading {
		holds = append(holds, "a NodeUpgrade step runs on the host")
	}
	return holds
}

// storageAliveProblems tells whether Ceph still sees the host. A host whose
// OSDs are up or whose monitor is in quorum is alive.
func storageAliveProblems(storage *storageLiveness) []string {
	if storage == nil {
		return nil
	}
	var problems []string
	if len(storage.OSDsUp) > 0 {
		problems = append(problems, fmt.Sprintf("ceph: OSDs %v of the host are up, so the host is alive", storage.OSDsUp))
	}
	for _, mon := range storage.Mons {
		if slices.Contains(storage.Quorum, mon) {
			problems = append(problems, fmt.Sprintf("ceph: the monitor %s of the host is in quorum, so the host is alive", mon))
		}
	}
	return problems
}

// quorumProblems lists why a power-off of the host could break the etcd or
// the Ceph monitor quorum, in case the host still takes part in them.
func quorumProblems(in fenceInput, storage *storageLiveness) []string {
	var problems []string
	if v1alpha1.HostHasRole(in.Host, v1alpha1.RoleControlPlane) {
		controllers := hostsWithRole(in.Hosts, v1alpha1.RoleControlPlane)
		need := len(controllers)/2 + 1
		var healthy []string
		for _, host := range controllers {
			if host.Name == in.Host.Name {
				continue
			}
			node, ok := findNode(in.Nodes, host.Name)
			reported := host.Status.ReportedAt
			if ok && nodeReady(node) && hostChecks(host).EtcdHealthy && reported != nil && withinBound(in.Now.Sub(reported.Time), reportFreshness) {
				healthy = append(healthy, host.Name)
			}
		}
		if len(healthy) < need {
			problems = append(problems, fmt.Sprintf("etcd: only %d other controllers are healthy (%s), a majority of %d needs %d", len(healthy), strings.Join(healthy, ", "), len(controllers), need))
		}
	}
	if storage != nil {
		for _, mon := range storage.Mons {
			if !slices.Contains(storage.Quorum, mon) {
				continue
			}
			need := storage.MonmapCount/2 + 1
			if len(storage.Quorum)-1 < need {
				problems = append(problems, fmt.Sprintf("ceph: without the monitor %s the quorum has %d of %d monitors, it needs %d", mon, len(storage.Quorum)-1, storage.MonmapCount, need))
			}
		}
	}
	return problems
}

func annotationTime(host v1alpha1.Host, key string) (time.Time, bool, error) {
	value := host.Annotations[key]
	if value == "" {
		return time.Time{}, false, nil
	}
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, true, fmt.Errorf("annotation %s: %q is not an RFC 3339 time", key, value)
	}
	return at, true, nil
}

// adminConfirmation reads the annotation of bedrock node fence
// --confirm-powered-off. It counts only for the current outage: it must be
// newer than the Ready transition and than the last lease renewal.
func adminConfirmation(in fenceInput) (time.Time, string, string) {
	at, found, err := annotationTime(in.Host, v1alpha1.AnnotationFenceConfirmedOff)
	if !found {
		return time.Time{}, "", ""
	}
	if err != nil {
		return time.Time{}, "", err.Error()
	}
	ready, since := nodeReadySince(in.Node)
	switch {
	case in.Node == nil:
		return time.Time{}, "", "the confirmation is ignored: the host has no Node"
	case ready:
		return time.Time{}, "", "the confirmation is ignored: the Node is Ready"
	case !at.After(since):
		return time.Time{}, "", fmt.Sprintf("the confirmation of %s is older than the outage (Node not Ready since %s); confirm again", at.Format(time.RFC3339), since.UTC().Format(time.RFC3339))
	case !at.After(leaseRenewedAt(in.Lease)):
		return time.Time{}, "", fmt.Sprintf("the confirmation of %s is older than the last lease renewal %s; the host was alive after it", at.Format(time.RFC3339), leaseRenewedAt(in.Lease).UTC().Format(time.RFC3339))
	case at.After(in.Now.Add(fenceSkew)):
		return time.Time{}, "", fmt.Sprintf("the confirmation of %s is in the future", at.Format(time.RFC3339))
	}
	by := strings.TrimSpace(in.Host.Annotations[v1alpha1.AnnotationFenceConfirmedBy])
	if by == "" {
		by = "an admin"
	}
	return at, by, ""
}

// fenceRequested reads the annotation of bedrock node fence (without
// --confirm-powered-off): power off through the BMC now.
func fenceRequested(in fenceInput) (bool, string) {
	at, found, err := annotationTime(in.Host, v1alpha1.AnnotationFenceRequested)
	if !found {
		return false, ""
	}
	if err != nil {
		return false, err.Error()
	}
	_, since := nodeReadySince(in.Node)
	if !at.After(since) {
		return false, "the fence request is older than the outage; run bedrock node fence again"
	}
	return true, ""
}

func unfenceRequested(host v1alpha1.Host) bool {
	at, found, err := annotationTime(host, v1alpha1.AnnotationUnfence)
	if !found || err != nil || host.Status.Fencing == nil || host.Status.Fencing.ConfirmedAt == nil {
		return false
	}
	return at.After(host.Status.Fencing.ConfirmedAt.Time)
}

// hostRunning tells whether the kubelet of the host renews its lease. It
// does not need the Node to be Ready: while the out-of-service taint holds
// the network pods off the host, its Node may stay NotReady.
func hostRunning(in fenceInput) bool {
	renewed := leaseRenewedAt(in.Lease)
	return in.Node != nil && !renewed.IsZero() && withinBound(in.Now.Sub(renewed), recoveredLeaseAge)
}

// rebooted tells whether the host came back after the fence: its kubelet
// renews the lease and reports another boot ID than at the confirmation.
func rebooted(in fenceInput) (bool, string) {
	if !hostRunning(in) {
		return false, ""
	}
	recorded := ""
	if in.Host.Status.Fencing != nil {
		recorded = in.Host.Status.Fencing.BootID
	}
	current := in.Node.Status.NodeInfo.BootID
	if recorded == "" || current == "" || recorded == current {
		return false, fmt.Sprintf("the host is back with the boot ID %q it had when it was fenced, so it did not restart. Power-cycle it, or run bedrock node unfence %s when you are sure that nothing of the old workloads runs", current, in.Host.Name)
	}
	return true, ""
}

// blocklistAddresses lists the addresses through which the host can talk
// to Ceph, as Ceph addresses for the OSD blocklist. Addresses that another
// host or Node has, and the shared addresses in exclude (the API VIP and
// LoadBalancer IPs, which move between hosts), are left out.
func blocklistAddresses(in fenceInput, exclude []string) []string {
	taken := map[string]bool{}
	for _, address := range exclude {
		if ip := net.ParseIP(strings.TrimSpace(address)); ip != nil {
			taken[ip.String()] = true
		}
	}
	for _, host := range in.Hosts {
		if host.Name == in.Host.Name {
			continue
		}
		for _, address := range hostAddresses(host, nil) {
			taken[address] = true
		}
	}
	for _, node := range in.Nodes {
		if node.Name == in.Host.Name {
			continue
		}
		for _, address := range hostAddresses(v1alpha1.Host{}, &node) {
			taken[address] = true
		}
	}
	var out []string
	for _, address := range hostAddresses(in.Host, in.Node) {
		if taken[address] {
			continue
		}
		out = append(out, cephAddress(address))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func hostAddresses(host v1alpha1.Host, node *corev1.Node) []string {
	var raw []string
	if node != nil {
		for _, address := range node.Status.Addresses {
			if address.Type == corev1.NodeInternalIP || address.Type == corev1.NodeExternalIP {
				raw = append(raw, address.Address)
			}
		}
		raw = append(raw, strings.Split(node.Annotations[fabricJoinAddressAnnotation], ",")...)
	}
	for _, link := range host.Status.Inventory.Links {
		raw = append(raw, link.Addresses...)
	}
	var out []string
	for _, address := range raw {
		address = strings.TrimSpace(address)
		if before, _, found := strings.Cut(address, "/"); found {
			address = before
		}
		ip := net.ParseIP(address)
		if ip == nil || !ip.IsGlobalUnicast() {
			continue
		}
		out = append(out, ip.String())
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// cephAddress is the blocklist form of an IP: port 0 and nonce 0 make Ceph
// block every client of the address.
func cephAddress(ip string) string {
	if strings.Contains(ip, ":") {
		return "[" + ip + "]:0/0"
	}
	return ip + ":0/0"
}

type blocklistEntry struct {
	Addr string `json:"addr"`
}

// parseBlocklist reads the addresses of ceph osd blocklist ls --format json.
// Ceph 20 (Tentacle) writes two arrays one after the other: the address
// blocklist and the range blocklist. An entry without addr is a range.
func parseBlocklist(data []byte) ([]string, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	out := []string{}
	for {
		var entries []blocklistEntry
		err := decoder.Decode(&entries)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("parse ceph osd blocklist ls: %w", err)
		}
		for _, entry := range entries {
			if entry.Addr != "" {
				out = append(out, entry.Addr)
			}
		}
	}
}

// parseQuorum reads quorum_names and the monitor count of ceph status.
func parseQuorum(data []byte) ([]string, int, error) {
	var status struct {
		Quorum []string `json:"quorum_names"`
		Monmap struct {
			NumMons int `json:"num_mons"`
		} `json:"monmap"`
	}
	if err := json.Unmarshal(data, &status); err != nil {
		return nil, 0, fmt.Errorf("parse ceph status: %w", err)
	}
	count := status.Monmap.NumMons
	if count == 0 {
		count = len(status.Quorum)
	}
	return status.Quorum, count, nil
}
