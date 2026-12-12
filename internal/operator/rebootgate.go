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
// not be fenced. Its own cordon does not count: an admin who cordoned the
// host still lets it reboot.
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
	before, after, read := r.cephProblems(ctx, host.Name, pending)
	// A check is as old as the ceph status it used. The next check of each
	// host is due an interval after it, so the hosts that share a status
	// are due together and share the next one too.
	at := metav1.NewTime(read)
	result := func(problems []string) *v1alpha1.RebootGateStatus {
		return &v1alpha1.RebootGateStatus{Allowed: len(problems) == 0, CheckedAt: at, Message: strings.Join(problems, "; ")}
	}
	if pending {
		gate = result(appendProblem(slices.Clone(others), after))
	}
	if required {
		problems := slices.Clone(others)
		if fencing := host.Status.Fencing; fencing != nil {
			problems = append(problems, fmt.Sprintf("the host itself is %s", fencing.Phase))
		}
		precheck = result(appendProblem(problems, before))
	}
	return precheck, gate, nil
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
// fenced: one of them is rebooting, recovering or in maintenance. The host
// itself is cordoned by the drain of kured and does not count.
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
