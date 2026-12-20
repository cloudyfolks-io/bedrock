package operator

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
)

const (
	// KuredRebootInProgressAnnotation is set by kured (annotateNodes) on
	// a Node as soon as the host needs a reboot, and removed after it.
	KuredRebootInProgressAnnotation = "weave.works/kured-reboot-in-progress"
	// rebootGateInterval is how often the gate checks Ceph and the other
	// hosts while a host waits for its reboot.
	rebootGateInterval = 10 * time.Second
)

// RebootGateReconciler makes two checks for kured.
//
// The pre-lock check (status.rebootPrecheck) runs for every host whose
// agent reports the sentinel /var/run/reboot-required. kured's sentinel
// command, bedrock reboot-gate --check, reports the reboot only when a check
// made after it started allows it, so kured takes no lock and drains no host
// while the reboot is not safe: Ceph must be HEALTH_OK with every PG
// active+clean (ceph status, not a Prometheus scrape: the alert
// BedrockRebootBlockedByCeph lags Ceph by a scrape and a rule evaluation),
// no other host may be down, cordoned or fenced, and the host itself must
// not be fenced. Its own cordon counts only for a host that runs a Ceph
// monitor or OSD (see ownCordonProblem): kured drains the host and its
// monitor and OSD pods do not start again on the cordoned Node, so Ceph
// would stay degraded until the uncordon. Such a host reboots only in
// maintenance (spec.maintenance, once the maintenance is complete). Any
// other cordoned host reboots itself.
//
// The post-drain check (status.rebootGate) runs while a Node carries kured's
// annotation, from before kured takes the lock until after the reboot.
// kured's reboot command, bedrock reboot-gate, waits for a check made after
// the drain. It accepts the Ceph warnings of the drain of this host (see
// cephProblem) and guards against a change between the pre-lock check and
// the lock, such as another host cordoned in that time.
type RebootGateReconciler struct {
	Client client.Client
	Exec   execFunc
	Now    func() time.Time

	// mu guards status, the last ceph status that was read. The pre-lock
	// checks of all hosts that need a reboot share it for half an interval,
	// so a cluster whose hosts all wait (apt writes the sentinel on every
	// host the same night) execs one ceph status per interval, not one per
	// host: each exec takes about a second in the rook operator pod, and the
	// checks of all hosts run one after the other.
	mu     sync.Mutex
	status *cephRead
}

// cephRead is a ceph status and when it was read.
type cephRead struct {
	at      time.Time
	out     []byte
	skipped bool
}

func (r *RebootGateReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *RebootGateReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var host v1alpha1.Host
	if err := r.Client.Get(ctx, req.NamespacedName, &host); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	var node corev1.Node
	err := r.Client.Get(ctx, client.ObjectKey{Name: host.Name}, &node)
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	pending := err == nil && node.Annotations[KuredRebootInProgressAnnotation] != ""
	required := host.Status.RebootRequired
	if !pending && !required {
		if host.Status.RebootGate == nil && host.Status.RebootPrecheck == nil {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, r.patch(ctx, &host, nil, nil)
	}
	now := r.now()
	if wait := latestCheck(host.Status, pending, required).Add(rebootGateInterval).Sub(now); wait > time.Second {
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	precheck, gate, err := r.check(ctx, host, pending, required)
	if err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: rebootGateInterval}, r.patch(ctx, &host, gate, precheck)
}

// latestCheck is the time of the last check that is still wanted. A check
// that is not wanted yet (the zero time) starts at once.
func latestCheck(status v1alpha1.HostStatus, pending, required bool) time.Time {
	var checks []time.Time
	for _, wanted := range []struct {
		on   bool
		gate *v1alpha1.RebootGateStatus
	}{{pending, status.RebootGate}, {required, status.RebootPrecheck}} {
		if !wanted.on {
			continue
		}
		if wanted.gate == nil {
			return time.Time{}
		}
		checks = append(checks, wanted.gate.CheckedAt.Time)
	}
	return slices.MinFunc(checks, func(a, b time.Time) int { return a.Compare(b) })
}

// check makes the wanted checks with one read of the Nodes, the Hosts and
// ceph status.
func (r *RebootGateReconciler) check(ctx context.Context, host v1alpha1.Host, pending, required bool) (precheck, gate *v1alpha1.RebootGateStatus, err error) {
	var nodes corev1.NodeList
	if err := r.Client.List(ctx, &nodes); err != nil {
		return nil, nil, err
	}
	var hosts v1alpha1.HostList
	if err := r.Client.List(ctx, &hosts); err != nil {
		return nil, nil, err
	}
	others := otherHostRebootProblems(host.Name, nodes.Items, hosts.Items)
	lock, err := r.kuredLockOf(ctx, host.Name)
	if err != nil {
		return nil, nil, err
	}
	var node *corev1.Node
	if i := slices.IndexFunc(nodes.Items, func(n corev1.Node) bool { return n.Name == host.Name }); i >= 0 {
		node = &nodes.Items[i]
	}
	// The host is cordoned by an admin, not by the drain of kured: before
	// the lock its Node says so, unless kured holds the lock for it (a
	// reboot in progress, kured cordoned it); after the lock kured's
	// record of the Node at the time of the lock says so.
	cordonedBefore := node != nil && node.Spec.Unschedulable && !(lock.held && !lock.cordoned)
	cordonedAfter := lock.held && lock.cordoned
	var cordon string
	if (required && cordonedBefore) || (pending && cordonedAfter) {
		cordon = r.ownCordonProblem(ctx, host, node)
	}
	// A host in maintenance is drained already: its monitor and OSDs are
	// down and carry noout. Before the lock its Ceph state is judged like
	// after the drain: degraded by this host only.
	maintained := v1alpha1.InMaintenance(host)
	before, after, read := r.cephProblems(ctx, host.Name, pending || (required && maintained))
	// A check is as old as the ceph status it used. The next check of each
	// host is due an interval after it, so the hosts that share a status
	// are due together and share the next one too.
	at := metav1.NewTime(read)
	result := func(problems []string) *v1alpha1.RebootGateStatus {
		return &v1alpha1.RebootGateStatus{Allowed: len(problems) == 0, CheckedAt: at, Message: strings.Join(problems, "; ")}
	}
	if pending {
		problems := slices.Clone(others)
		if cordonedAfter {
			problems = appendProblem(problems, cordon)
		}
		gate = result(appendProblem(problems, after))
	}
	if required {
		problems := slices.Clone(others)
		if fencing := host.Status.Fencing; fencing != nil {
			problems = append(problems, fmt.Sprintf("the host itself is %s", fencing.Phase))
		}
		if cordonedBefore {
			problems = appendProblem(problems, cordon)
		}
		if host.Spec.Maintenance && !maintained {
			problems = append(problems, "the host is entering maintenance: it reboots once the maintenance is complete")
		}
		if maintained {
			precheck = result(appendProblem(problems, after))
		} else {
			precheck = result(appendProblem(problems, before))
		}
	}
	return precheck, gate, nil
}

// ownCordonProblem says why the host, cordoned by an admin, must not
// reboot itself: it runs a Ceph monitor or OSD, and kured's drain stops
// them. Their pods do not start again on the cordoned Node, so Ceph would
// stay degraded (a monitor and the OSDs of the host down, every PG with a
// copy less) until someone uncordons the host, and the Ceph warning would
// hold the reboots of all other hosts. A host in maintenance (asked for and
// complete, see v1alpha1.InMaintenance) reboots: there the admin expects
// the outage, and its OSDs carry noout. A host without such a daemon
// reboots too.
func (r *RebootGateReconciler) ownCordonProblem(ctx context.Context, host v1alpha1.Host, node *corev1.Node) string {
	if v1alpha1.InMaintenance(host) {
		return ""
	}
	daemons, err := cephDaemonsOn(ctx, r.Client, host.Name, node)
	if err != nil {
		return "the host itself is cordoned and its Ceph daemons cannot be listed: " + err.Error()
	}
	if len(daemons) == 0 {
		return ""
	}
	if host.Spec.Maintenance {
		return fmt.Sprintf("the host itself is cordoned and runs Ceph %s; its maintenance is not complete (see the condition MaintenanceMode of the Host)", strings.Join(daemons, ", "))
	}
	return fmt.Sprintf("the host itself is cordoned and runs Ceph %s, which would not start again after the reboot until the host is uncordoned (uncordon it, or set spec.maintenance: true on the Host to reboot it anyway)", strings.Join(daemons, ", "))
}

// rookDaemonApps are the Rook daemons whose pods a cordoned host does not
// start again after its reboot and whose loss degrades Ceph: monitors and
// OSDs. The other daemons of a host (mgr, MDS, RGW, CSI) have replicas on
// other hosts or run as DaemonSets that tolerate the cordon.
var rookDaemonApps = []string{"rook-ceph-mon", "rook-ceph-osd"}

// cephDaemonsOn lists the Ceph monitors and OSDs that belong to the host
// name (Node node, nil when it has none), as "mon.<id>" and "osd.<id>". A
// daemon belongs to the host when Rook pinned its Deployment there (a
// node selector or a required node affinity on the hostname, or for an
// OSD its CRUSH host), or when one of its pods runs or waits there: a pod
// scheduled to the Node, or a Pending pod pinned to it. Rook keeps these
// Deployments for as long as the daemon exists, also while its pod is
// Pending or restarting, so they are the record of what the host runs; the
// pods add a daemon that runs there without such a pin. A Deployment
// scaled to 0 runs nothing, and its outage does not come from the reboot.
// The storage roles of the Host are not used: a ceph-osd host whose disks
// Rook has not taken runs no OSD, and Rook places its monitors on any host.
func cephDaemonsOn(ctx context.Context, c client.Client, name string, node *corev1.Node) ([]string, error) {
	names := []string{name}
	crushHost := crushName(name)
	if node != nil && node.Labels[corev1.LabelHostname] != "" {
		names = append(names, node.Labels[corev1.LabelHostname])
		crushHost = crushName(node.Labels[corev1.LabelHostname])
	}
	var daemons []string
	add := func(meta metav1.ObjectMeta) {
		daemon := rookDaemonName(meta)
		if !slices.Contains(daemons, daemon) {
			daemons = append(daemons, daemon)
		}
	}
	for _, app := range rookDaemonApps {
		var deployments appsv1.DeploymentList
		if err := c.List(ctx, &deployments, client.InNamespace(storageNamespace), client.MatchingLabels{"app": app}); err != nil {
			return nil, err
		}
		for _, deployment := range deployments.Items {
			if deployment.Spec.Replicas != nil && *deployment.Spec.Replicas == 0 {
				continue
			}
			if pinnedTo(deployment.Spec.Template.Spec, names) || (app == "rook-ceph-osd" && deployment.Labels["topology-location-host"] == crushHost) {
				add(deployment.ObjectMeta)
			}
		}
		var pods corev1.PodList
		if err := c.List(ctx, &pods, client.InNamespace(storageNamespace), client.MatchingLabels{"app": app}); err != nil {
			return nil, err
		}
		for _, pod := range pods.Items {
			if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
				continue
			}
			if pod.Spec.NodeName == name || (pod.Spec.NodeName == "" && pinnedTo(pod.Spec, names)) {
				add(pod.ObjectMeta)
			}
		}
	}
	slices.Sort(daemons)
	return daemons, nil
}

// rookDaemonName names a Rook monitor or OSD from the labels that Rook puts
// on its Deployment and pods.
func rookDaemonName(meta metav1.ObjectMeta) string {
	switch {
	case meta.Labels["app"] == "rook-ceph-mon" && meta.Labels["mon"] != "":
		return "mon." + meta.Labels["mon"]
	case meta.Labels["app"] == "rook-ceph-osd" && meta.Labels["ceph-osd-id"] != "":
		return "osd." + meta.Labels["ceph-osd-id"]
	}
	return meta.Name
}

// pinnedTo tells whether a pod spec can only run on a host with one of the
// hostnames names: its node selector names the host, or every term of its
// required node affinity allows only these hostnames (or Node names).
func pinnedTo(spec corev1.PodSpec, names []string) bool {
	if hostname, ok := spec.NodeSelector[corev1.LabelHostname]; ok {
		return slices.Contains(names, hostname)
	}
	if spec.Affinity == nil || spec.Affinity.NodeAffinity == nil || spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return false
	}
	terms := spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) == 0 {
		return false
	}
	within := func(requirements []corev1.NodeSelectorRequirement, key string) bool {
		return slices.ContainsFunc(requirements, func(requirement corev1.NodeSelectorRequirement) bool {
			return requirement.Key == key && requirement.Operator == corev1.NodeSelectorOpIn && len(requirement.Values) > 0 &&
				!slices.ContainsFunc(requirement.Values, func(value string) bool { return !slices.Contains(names, value) })
		})
	}
	for _, term := range terms {
		if !within(term.MatchExpressions, corev1.LabelHostname) && !within(term.MatchFields, metav1.ObjectNameField) {
			return false
		}
	}
	return true
}

// kuredLock is what kured's lock says about a host: whether kured holds it
// for the host, and whether the Node was cordoned when kured took it.
type kuredLock struct {
	held, cordoned bool
}

const (
	kuredNamespace = "kube-system"
	kuredDaemonSet = "kured"
	// KuredNodeLockAnnotation is kured's lock on its DaemonSet. kured
	// records the Node's spec.unschedulable at the time it took the lock in
	// metadata.unschedulable and leaves such a Node cordoned after the
	// reboot.
	KuredNodeLockAnnotation = "weave.works/kured-node-lock"
)

type kuredLockEntry struct {
	NodeID   string `json:"nodeID"`
	Metadata struct {
		Unschedulable bool `json:"unschedulable"`
	} `json:"metadata"`
}

// kuredLockOf reads kured's lock for the host name. kured 1.23 writes one
// entry ({"nodeID":...,"metadata":{"unschedulable":...}}) with
// --concurrency=1 and a list of them ({"locks":[...]}) above. Without the
// DaemonSet, without a lock, or with a lock that cannot be parsed, kured
// holds no lock for the host.
func (r *RebootGateReconciler) kuredLockOf(ctx context.Context, name string) (kuredLock, error) {
	entries, err := kuredLockEntries(ctx, r.Client)
	if err != nil {
		return kuredLock{}, err
	}
	for _, entry := range entries {
		if entry.NodeID == name {
			return kuredLock{held: true, cordoned: entry.Metadata.Unschedulable}, nil
		}
	}
	return kuredLock{}, nil
}

// kuredLockEntries reads the entries of kured's lock. Without the
// DaemonSet, without a lock, or with a lock that cannot be parsed, there
// is none.
func kuredLockEntries(ctx context.Context, c client.Reader) ([]kuredLockEntry, error) {
	var daemonSet appsv1.DaemonSet
	err := c.Get(ctx, client.ObjectKey{Namespace: kuredNamespace, Name: kuredDaemonSet}, &daemonSet)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var value struct {
		kuredLockEntry
		Locks []kuredLockEntry `json:"locks"`
	}
	if json.Unmarshal([]byte(daemonSet.Annotations[KuredNodeLockAnnotation]), &value) != nil {
		return nil, nil
	}
	var entries []kuredLockEntry
	for _, entry := range append(value.Locks, value.kuredLockEntry) {
		if entry.NodeID != "" {
			entries = append(entries, entry)
		}
	}
	return entries, nil
}

// kuredLocks lists the Nodes for which kured holds its reboot lock.
func kuredLocks(ctx context.Context, c client.Reader) ([]string, error) {
	entries, err := kuredLockEntries(ctx, c)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.NodeID)
	}
	slices.Sort(names)
	return names, nil
}

func appendProblem(problems []string, problem string) []string {
	if problem != "" {
		problems = append(problems, problem)
	}
	return problems
}

// cephProblems reads ceph status once. before is why Ceph does not allow
// the reboot before the drain: anything but HEALTH_OK with every PG
// active+clean. after is why it does not allow it after the drain of the
// host name (see cephProblem); it is judged only when drained is true. A
// status that cannot be read holds the reboot. read is when the status was
// read: a check after the drain always reads it now, a check before the
// lock may use the status of another host's check from less than half an
// interval ago.
func (r *RebootGateReconciler) cephProblems(ctx context.Context, name string, drained bool) (before, after string, read time.Time) {
	unreadable := func(err error) string { return "ceph: cannot read the status: " + err.Error() }
	status, err := r.cephStatus(ctx, drained)
	if err != nil {
		return unreadable(err), unreadable(err), r.now()
	}
	if status.skipped {
		return "", "", status.at
	}
	report, err := parseCephStatus(status.out)
	if err != nil {
		return unreadable(err), unreadable(err), status.at
	}
	before = cephHealthProblem(report)
	if !drained || report.Health == cephHealthOK {
		return before, before, status.at
	}
	after, err = r.cephProblem(ctx, name, status.out, report)
	if err != nil {
		after = unreadable(err)
	}
	return before, after, status.at
}

// cephStatus returns the shared ceph status while it is younger than half
// an interval, unless fresh is true, and reads it otherwise.
func (r *RebootGateReconciler) cephStatus(ctx context.Context, fresh bool) (cephRead, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if !fresh && r.status != nil && now.Sub(r.status.at) < rebootGateInterval/2 && !now.Before(r.status.at) {
		return *r.status, nil
	}
	out, skipped, err := runCeph(ctx, r.Client, r.Exec, cephCommand())
	if err != nil {
		r.status = nil
		return cephRead{}, err
	}
	r.status = &cephRead{at: now, out: out, skipped: skipped}
	return *r.status, nil
}

// cephDrainChecks are the health checks that the drain of the host that
// reboots raises by itself: kured evicts its monitors and OSDs, Rook sets
// noout on the host, and the PGs of its OSDs run undersized. The gate
// checks after the drain, so these checks are expected then.
var cephDrainChecks = []string{"MON_DOWN", "OSD_DOWN", "OSD_FLAGS", "OSD_HOST_DOWN", "PG_DEGRADED"}

// cephProblem says why Ceph does not allow the reboot of the host name
// after its drain; out and report are the ceph status, which is not
// HEALTH_OK. After kured drained the host, Ceph is HEALTH_WARN because of
// the daemons of the host itself; that allows the reboot when nothing else
// is wrong: every check is one of cephDrainChecks, every PG is active,
// every OSD that is down and every monitor out of quorum is on this host.
// Anything else holds the reboot.
func (r *RebootGateReconciler) cephProblem(ctx context.Context, name string, out []byte, report cephReport) (string, error) {
	var status cephDrainStatus
	if err := json.Unmarshal(out, &status); err != nil {
		return "", fmt.Errorf("parse ceph status: %w", err)
	}
	var tree []byte
	var err error
	if status.has("OSD_DOWN") || status.has("OSD_HOST_DOWN") {
		tree, _, err = runCeph(ctx, r.Client, r.Exec, cephOSDTreeCommand())
		if err != nil {
			return "", err
		}
	}
	var monHosts map[string]string
	if status.has("MON_DOWN") {
		if monHosts, err = r.monitorHosts(ctx); err != nil {
			return "", err
		}
	}
	return drainedCephProblem(name, report, status, tree, monHosts)
}

func cephOSDTreeCommand() []string {
	return []string{"ceph", "osd", "tree", "--format", "json", "--connect-timeout=10", rookConfFlag}
}

// monitorHosts maps each Rook monitor to the host that its Deployment is
// pinned to.
func (r *RebootGateReconciler) monitorHosts(ctx context.Context) (map[string]string, error) {
	var deployments appsv1.DeploymentList
	if err := r.Client.List(ctx, &deployments, client.InNamespace(storageNamespace), client.MatchingLabels{"app": "rook-ceph-mon"}); err != nil {
		return nil, err
	}
	hosts := map[string]string{}
	for _, deployment := range deployments.Items {
		if mon := deployment.Labels["mon"]; mon != "" {
			hosts[mon] = deployment.Spec.Template.Spec.NodeSelector[corev1.LabelHostname]
		}
	}
	return hosts, nil
}

type cephDrainStatus struct {
	Health struct {
		Status string                     `json:"status"`
		Checks map[string]json.RawMessage `json:"checks"`
	} `json:"health"`
	QuorumNames []string `json:"quorum_names"`
}

func (s cephDrainStatus) has(check string) bool {
	_, ok := s.Health.Checks[check]
	return ok
}

// drainedCephProblem judges a Ceph status that is not HEALTH_OK while the
// host name reboots (see cephProblem). tree is the output of ceph osd tree
// and monHosts maps the monitors to their hosts.
func drainedCephProblem(name string, report cephReport, status cephDrainStatus, tree []byte, monHosts map[string]string) (string, error) {
	var other []string
	for check := range status.Health.Checks {
		if !slices.Contains(cephDrainChecks, check) {
			other = append(other, check)
		}
	}
	slices.Sort(other)
	switch {
	case report.Health != "HEALTH_WARN" || len(status.Health.Checks) == 0:
		return fmt.Sprintf("ceph: health is %s", report.Health), nil
	case len(other) > 0:
		return fmt.Sprintf("ceph: health is %s (%s)", report.Health, strings.Join(other, ", ")), nil
	case report.UpOSDs == 0:
		return "ceph: no OSD is up", nil
	case report.ActivePGs != report.PGs:
		return fmt.Sprintf("ceph: %d of %d PGs are not active", report.PGs-report.ActivePGs, report.PGs), nil
	}
	if status.has("MON_DOWN") {
		var away []string
		for mon, host := range monHosts {
			if host != name && !slices.Contains(status.QuorumNames, mon) {
				away = append(away, fmt.Sprintf("mon.%s on %s", mon, cmp.Or(host, "an unknown host")))
			}
		}
		if len(monHosts) == 0 {
			away = append(away, "the monitors of the hosts are unknown")
		}
		if len(away) > 0 {
			slices.Sort(away)
			return "ceph: out of quorum: " + strings.Join(away, ", "), nil
		}
	}
	if tree != nil {
		down, err := downOSDsElsewhere(name, tree)
		if err != nil {
			return "", err
		}
		if len(down) > 0 {
			return "ceph: down: " + strings.Join(down, ", "), nil
		}
	}
	return "", nil
}

// downOSDsElsewhere lists the OSDs that are down and not on the host name.
func downOSDsElsewhere(name string, tree []byte) ([]string, error) {
	var parsed struct {
		Nodes []struct {
			ID       int64   `json:"id"`
			Name     string  `json:"name"`
			Type     string  `json:"type"`
			Status   string  `json:"status"`
			Children []int64 `json:"children"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(tree, &parsed); err != nil {
		return nil, fmt.Errorf("parse ceph osd tree: %w", err)
	}
	hostOf := map[int64]string{}
	for _, node := range parsed.Nodes {
		if node.Type == "host" {
			for _, child := range node.Children {
				hostOf[child] = node.Name
			}
		}
	}
	var down []string
	for _, node := range parsed.Nodes {
		if node.Type == "osd" && node.Status != "up" && hostOf[node.ID] != name {
			down = append(down, fmt.Sprintf("%s on %s", node.Name, cmp.Or(hostOf[node.ID], "an unknown host")))
		}
	}
	slices.Sort(down)
	return down, nil
}

// otherHostRebootProblems lists the other hosts that are down, cordoned or
// fenced: one of them is rebooting, recovering or in maintenance. The
// cordon of the host itself is judged by ownCordonProblem.
func otherHostRebootProblems(name string, nodes []corev1.Node, hosts []v1alpha1.Host) []string {
	var problems []string
	for _, node := range nodes {
		if node.Name == name {
			continue
		}
		switch {
		case !nodeReady(node):
			problems = append(problems, fmt.Sprintf("the Node %s is not Ready", node.Name))
		case node.Spec.Unschedulable:
			problems = append(problems, fmt.Sprintf("the Node %s is cordoned", node.Name))
		}
	}
	for _, host := range hosts {
		if host.Name != name && host.Status.Fencing != nil {
			problems = append(problems, fmt.Sprintf("the host %s is %s", host.Name, host.Status.Fencing.Phase))
		}
		if host.Name != name && host.Status.Maintenance != nil {
			problems = append(problems, fmt.Sprintf("the host %s is in maintenance (%s)", host.Name, host.Status.Maintenance.Phase))
		}
	}
	slices.Sort(problems)
	return problems
}

func (r *RebootGateReconciler) patch(ctx context.Context, host *v1alpha1.Host, gate, precheck *v1alpha1.RebootGateStatus) error {
	patched := host.DeepCopy()
	patched.Status.RebootGate = gate
	patched.Status.RebootPrecheck = precheck
	return r.Client.Status().Patch(ctx, patched, client.MergeFrom(host))
}

func (r *RebootGateReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("rebootgate").
		For(&v1alpha1.Host{}).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: obj.GetName()}}}
		})).
		Complete(r)
}
