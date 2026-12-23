package operator

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const (
	// MaintenanceHostLabel marks the VirtualMachineInstanceMigrations that
	// the operator creates to move the VMs off a host that enters
	// maintenance. The value is the host name.
	MaintenanceHostLabel = "bedrock.cloudyfolks.io/maintenance-host"

	// maintenanceStepInterval is how often the operator looks again while
	// it enters or leaves a maintenance.
	maintenanceStepInterval = 10 * time.Second
	// maintenanceRefusedInterval is how often it checks again a maintenance
	// that it refused.
	maintenanceRefusedInterval = 30 * time.Second
	// maintenanceHoldInterval is how often it checks the cordon and the
	// noout flags of a host in maintenance.
	maintenanceHoldInterval = time.Minute
	// maintenanceMigrationAttempts is how many migrations of one VM the
	// operator starts before it waits for an admin.
	maintenanceMigrationAttempts = 3
	maintenanceEventComponent    = "bedrock-maintenance"
)

var vmimGVK = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachineInstanceMigration"}

// cephInformationalChecks are the Ceph health checks that do not hold a
// maintenance. They say nothing about the redundancy or the availability of
// the data: a daemon crashed in the last two weeks, an insecure global_id
// reclaim, a pool without an application tag, telemetry. Any other check
// holds it: a warning about OSDs, monitors, PGs, flags, capacity or slow
// operations means the data has less redundancy than the maintenance takes
// away, or that someone else works on the cluster.
var cephInformationalChecks = []string{
	"RECENT_CRASH",
	"RECENT_MGR_MODULE_CRASH",
	"AUTH_INSECURE_GLOBAL_ID_RECLAIM",
	"AUTH_INSECURE_GLOBAL_ID_RECLAIM_ALLOWED",
	"POOL_APP_NOT_ENABLED",
	"TELEMETRY_CHANGED",
}

// MaintenanceReconciler takes a host out of service and back (Host
// spec.maintenance), see docs/maintenance.md.
//
// Entering: the operator checks first that the cluster survives the loss of
// the host (maintenanceProblems) and refuses with the condition
// MaintenanceMode=False, reason MaintenanceRefused, while it does not; it
// checks again every 30 s. Then it writes status.maintenance (phase
// Entering) before it acts, cordons the Node, sets noout on the OSDs of the
// host (per OSD: Rook clears the noout of a CRUSH host that it does not
// drain itself), live-migrates the VMs of the host with
// VirtualMachineInstanceMigrations, then evicts the other pods through the
// eviction API, so PodDisruptionBudgets hold. When the Node runs nothing
// but DaemonSet pods, the phase is InMaintenance and the condition True.
//
// Leaving: it uncordons the Node, waits for the OSDs of the host to be up,
// clears their noout, and waits for the monitors of the host to be in
// quorum and every PG to be active+clean. Then it drops status.maintenance
// and the condition is False, reason NotInMaintenance.
//
// Every step reads the live state and is safe to repeat, so a restarted
// operator continues. A Host that bedrock node remove takes out of the
// cluster is left alone.
type MaintenanceReconciler struct {
	Client    client.Client
	APIReader client.Reader
	Exec      execFunc
	Recorder  record.EventRecorder
	Now       func() time.Time
	// Release is the version of the release that the operator embeds.
	Release string
	// Addons are the addons that can hold back a maintenance. Nil is
	// addons.Known.
	Addons []addons.Definition
}

func (r *MaintenanceReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *MaintenanceReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *MaintenanceReconciler) event(host *platformv1.Host, kind, reason, message string) {
	if r.Recorder != nil {
		r.Recorder.Event(host, kind, reason, message)
	}
}

func (r *MaintenanceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var host platformv1.Host
	if err := r.reader().Get(ctx, req.NamespacedName, &host); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if host.DeletionTimestamp != nil {
		return r.finalize(ctx, &host)
	}
	if removing(host) {
		return ctrl.Result{}, nil
	}
	status := host.Status.Maintenance
	// The finalizer is on a Host exactly while it has status.maintenance:
	// a Host out of maintenance has nothing to undo and is deleted without
	// the operator. This also adds it to a Host that entered maintenance
	// under an operator without the finalizer.
	if err := ensureMaintenanceFinalizer(ctx, r.Client, &host, status != nil); err != nil {
		return ctrl.Result{}, err
	}
	switch {
	case host.Spec.Maintenance && status == nil:
		return r.admit(ctx, &host)
	case host.Spec.Maintenance && status.Phase == platformv1.MaintenancePhaseInMaintenance:
		return r.hold(ctx, &host)
	case host.Spec.Maintenance:
		return r.enter(ctx, &host)
	case status != nil:
		return r.leave(ctx, &host)
	}
	condition := meta.FindStatusCondition(host.Status.Conditions, platformv1.ConditionMaintenanceMode)
	if condition == nil || condition.Reason == platformv1.ReasonNotInMaintenance {
		return ctrl.Result{}, nil
	}
	message := "the host is not in maintenance"
	if condition.Reason == platformv1.ReasonMaintenanceRefused {
		message = "the maintenance was refused and is no longer asked for"
	}
	return ctrl.Result{}, r.setStatus(ctx, &host, nil, metav1.ConditionFalse, platformv1.ReasonNotInMaintenance, message)
}

// setStatus writes status.maintenance and the condition MaintenanceMode
// together, with an optimistic lock.
//
// The agent writes other fields of the Host status every few seconds.
// On conflict, retry the write on the latest Host as long as its spec and
// status.maintenance are still those the step was decided on. Otherwise
// return the conflict and decide again on the next reconcile.
func (r *MaintenanceReconciler) setStatus(ctx context.Context, host *platformv1.Host, status *platformv1.HostMaintenanceStatus, conditionStatus metav1.ConditionStatus, reason, message string) error {
	if len(message) > 32768 {
		message = message[:32768]
	}
	base := host.DeepCopy()
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		patched := base.DeepCopy()
		patched.Status.Maintenance = status.DeepCopy()
		commonv1.SetCondition(&patched.Status.Conditions, metav1.Condition{Type: platformv1.ConditionMaintenanceMode, Status: conditionStatus, Reason: reason, Message: message, ObservedGeneration: host.Generation})
		if equalMaintenance(base.Status, patched.Status) {
			*host = *patched
			return nil
		}
		err := r.Client.Status().Patch(ctx, patched, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
		if err == nil {
			*host = *patched
			return nil
		}
		if !apierrors.IsConflict(err) {
			return err
		}
		var latest platformv1.Host
		if getErr := r.reader().Get(ctx, client.ObjectKeyFromObject(host), &latest); getErr != nil {
			return getErr
		}
		if latest.Generation != host.Generation || !equalStatusMaintenance(latest.Status.Maintenance, host.Status.Maintenance) {
			return fmt.Errorf("the Host %s changed while the maintenance stepped, deciding again: %v", host.Name, err)
		}
		base = &latest
		return err
	})
}

func equalStatusMaintenance(a, b *platformv1.HostMaintenanceStatus) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}

func equalMaintenance(a, b platformv1.HostStatus) bool {
	before := meta.FindStatusCondition(a.Conditions, platformv1.ConditionMaintenanceMode)
	after := meta.FindStatusCondition(b.Conditions, platformv1.ConditionMaintenanceMode)
	if before == nil || after == nil || before.Status != after.Status || before.Reason != after.Reason || before.Message != after.Message || before.ObservedGeneration != after.ObservedGeneration {
		return false
	}
	return equalStatusMaintenance(a.Maintenance, b.Maintenance)
}

// maintenanceFacts is what the checks before a maintenance need.
type maintenanceFacts struct {
	Host  platformv1.Host
	Node  *corev1.Node
	Hosts []platformv1.Host
	Nodes []corev1.Node
	// Applying is true while the operator applies a release.
	Applying bool
	// Rolling names the addon rolls that hold a maintenance back.
	Rolling []string
	// VMIs are the VirtualMachineInstances on the Node of the host.
	VMIs []unstructured.Unstructured
	VMs  []unstructured.Unstructured
	// Ceph is nil without a CephCluster.
	Ceph      *maintenanceCeph
	CephError string
	Now       time.Time
}

// maintenanceCeph is the Ceph state that the checks need.
type maintenanceCeph struct {
	Report      cephReport
	Checks      []string
	Quorum      []string
	MonmapCount int
	Tree        crushTree
	Pools       []cephPool
	// Mons are the monitors of the host.
	Mons []string
	// CrushHost is the CRUSH bucket of the host.
	CrushHost string
}

// maintenanceProblems lists why the host must not enter maintenance now.
// Each problem is something that the loss of the host would make worse
// than one more failure can survive, or another planned outage that runs.
func maintenanceProblems(f maintenanceFacts) []string {
	var problems []string
	problems = append(problems, maintenanceHostProblems(f)...)
	problems = append(problems, maintenanceOtherProblems(f)...)
	problems = append(problems, maintenanceEtcdProblems(f)...)
	problems = append(problems, maintenanceCephProblems(f)...)
	problems = append(problems, maintenanceVMProblems(f)...)
	return problems
}

func maintenanceHostProblems(f maintenanceFacts) []string {
	var problems []string
	switch {
	case f.Node == nil:
		problems = append(problems, "the host has no Node")
	case !nodeReady(*f.Node):
		problems = append(problems, "the Node of the host is not Ready: its VMs cannot live-migrate and its pods cannot be drained (spec.maintenance still holds automatic fencing; fence the host or bring it back first)")
	}
	if fencing := f.Host.Status.Fencing; fencing != nil {
		problems = append(problems, fmt.Sprintf("the host itself is %s", fencing.Phase))
	}
	return problems
}

func maintenanceOtherProblems(f maintenanceFacts) []string {
	var problems []string
	for _, host := range f.Hosts {
		if host.Name == f.Host.Name {
			continue
		}
		if status := host.Status.Maintenance; status != nil {
			problems = append(problems, fmt.Sprintf("the host %s is in maintenance (%s): one host at a time", host.Name, status.Phase))
		}
		if host.Status.Fencing != nil {
			problems = append(problems, fmt.Sprintf("the host %s is %s", host.Name, host.Status.Fencing.Phase))
		}
		if removing(host) {
			problems = append(problems, fmt.Sprintf("bedrock node remove takes the host %s out of the cluster", host.Name))
		}
	}
	others := 0
	for _, node := range f.Nodes {
		if node.Name == f.Host.Name {
			continue
		}
		switch {
		case slices.ContainsFunc(f.Hosts, func(host platformv1.Host) bool { return host.Name == node.Name && host.Status.Maintenance != nil }):
			// Already named above; its cordon is part of its maintenance.
		case !nodeReady(node):
			problems = append(problems, fmt.Sprintf("the Node %s is not Ready", node.Name))
		case node.Spec.Unschedulable:
			problems = append(problems, fmt.Sprintf("the Node %s is cordoned", node.Name))
		case schedulable(node):
			others++
		}
	}
	if f.Node != nil && others == 0 {
		problems = append(problems, "no other Ready and schedulable Node can take the VMs and pods of the host")
	}
	if f.Applying {
		problems = append(problems, "a release is being applied")
	}
	problems = append(problems, f.Rolling...)
	return problems
}

// maintenanceEtcdProblems refuses the maintenance of a controller when the
// other controllers do not hold an etcd majority without it.
func maintenanceEtcdProblems(f maintenanceFacts) []string {
	if !platformv1.HostHasRole(f.Host, platformv1.RoleControlPlane) {
		return nil
	}
	controllers := hostsWithRole(f.Hosts, platformv1.RoleControlPlane)
	if !slices.ContainsFunc(controllers, func(host platformv1.Host) bool { return host.Name == f.Host.Name }) {
		controllers = append(controllers, f.Host)
	}
	if len(controllers) == 1 {
		return []string{"etcd: the host is the only controller; the cluster cannot run without it"}
	}
	need := len(controllers)/2 + 1
	var healthy []string
	for _, host := range controllers {
		if host.Name == f.Host.Name {
			continue
		}
		// A controller in maintenance may be powered off at any time: it
		// does not count.
		node, ok := findNode(f.Nodes, host.Name)
		reported := host.Status.ReportedAt
		if ok && nodeReady(node) && host.Status.Maintenance == nil && hostChecks(host).EtcdHealthy && reported != nil && withinBound(f.Now.Sub(reported.Time), reportFreshness) {
			healthy = append(healthy, host.Name)
		}
	}
	if len(healthy) < need {
		verb := "are"
		if len(healthy) == 1 {
			verb = "is"
		}
		return []string{fmt.Sprintf("etcd: without the host only %d of %d controllers %s healthy (%s), etcd needs %d for its quorum", len(healthy), len(controllers), verb, cmpOr(strings.Join(healthy, ", "), "none"), need)}
	}
	return nil
}

// maintenanceCephProblems holds the maintenance unless Ceph has its full
// redundancy: the maintenance takes one copy of every PG of the host away
// for as long as it lasts, so a PG that already misses a copy would drop
// below min_size (I/O stops) or lose its last copy. The rules:
//   - HEALTH_ERR holds;
//   - every health check holds but cephInformationalChecks;
//   - every PG must be active+clean;
//   - the monitors of the host must leave a quorum;
//   - every pool must keep min_size hosts with OSDs up and in.
func maintenanceCephProblems(f maintenanceFacts) []string {
	if f.CephError != "" {
		return []string{"ceph: cannot read the state: " + f.CephError}
	}
	ceph := f.Ceph
	if ceph == nil {
		return nil
	}
	var problems []string
	var blocking []string
	for _, check := range ceph.Checks {
		if !slices.Contains(cephInformationalChecks, check) {
			blocking = append(blocking, check)
		}
	}
	switch {
	case ceph.Report.Health == "HEALTH_ERR":
		problems = append(problems, fmt.Sprintf("ceph: health is HEALTH_ERR (%s)", strings.Join(ceph.Checks, ", ")))
	case len(blocking) > 0:
		problems = append(problems, fmt.Sprintf("ceph: health is %s (%s)", ceph.Report.Health, strings.Join(blocking, ", ")))
	}
	if problem := cephPGProblem(ceph.Report); problem != "" {
		problems = append(problems, problem)
	}
	need := ceph.MonmapCount/2 + 1
	for _, mon := range ceph.Mons {
		if slices.Contains(ceph.Quorum, mon) && len(ceph.Quorum)-1 < need {
			problems = append(problems, fmt.Sprintf("ceph: without the monitor %s the quorum has %d of %d monitors, it needs %d", mon, len(ceph.Quorum)-1, ceph.MonmapCount, need))
		}
	}
	if len(ceph.Tree.osds(ceph.CrushHost)) > 0 {
		left := len(ceph.Tree.dataHosts(ceph.CrushHost))
		short := map[int][]string{}
		for _, pool := range ceph.Pools {
			if left < pool.MinSize {
				short[pool.MinSize] = append(short[pool.MinSize], pool.Name)
			}
		}
		for _, size := range slices.Sorted(maps.Keys(short)) {
			pools := short[size]
			slices.Sort(pools)
			what := "pool " + pools[0] + " needs"
			if len(pools) > 1 {
				what = fmt.Sprintf("%d pools (%s) need", len(pools), strings.Join(firstN(pools, 5), ", "))
			}
			others := countOf(left, "other host") + " have them"
			if left == 1 {
				others = "1 other host has them"
			}
			problems = append(problems, fmt.Sprintf("ceph: %s %s with OSDs up for min_size %d, only %s; the I/O would stop", what, countOf(size, "host"), size, others))
		}
	}
	return problems
}

// maintenanceVMProblems refuses a host with a VM that cannot live-migrate,
// unless its VirtualMachine allows a shutdown (the annotation
// bedrock.cloudyfolks.io/allow-shutdown=true): the maintenance never stops a
// VM without that consent.
func maintenanceVMProblems(f maintenanceFacts) []string {
	var problems []string
	for _, instance := range f.VMIs {
		migratable, reason := liveMigratable(instance)
		if migratable || allowsShutdown(f.VMs, instance.GetNamespace(), instance.GetName()) {
			continue
		}
		problems = append(problems, fmt.Sprintf("vms: %s/%s cannot live-migrate (%s) and lacks %s=true", instance.GetNamespace(), instance.GetName(), reason, allowShutdownAnnotation))
	}
	return problems
}

// admit checks a maintenance that was asked for and starts it, or refuses
// it with the reasons.
func (r *MaintenanceReconciler) admit(ctx context.Context, host *platformv1.Host) (ctrl.Result, error) {
	facts, err := r.facts(ctx, *host)
	if err != nil {
		return ctrl.Result{}, err
	}
	if problems := maintenanceProblems(facts); len(problems) > 0 {
		message := "refused, checked again every 30 s (set spec.maintenance to false to cancel): " + strings.Join(problems, "; ")
		previous := meta.FindStatusCondition(host.Status.Conditions, platformv1.ConditionMaintenanceMode)
		if previous == nil || previous.Reason != platformv1.ReasonMaintenanceRefused {
			r.event(host, corev1.EventTypeWarning, platformv1.ReasonMaintenanceRefused, message)
		}
		return requeueAfter(maintenanceRefusedInterval, r.setStatus(ctx, host, nil, metav1.ConditionFalse, platformv1.ReasonMaintenanceRefused, message))
	}
	if err := ensureMaintenanceFinalizer(ctx, r.Client, host, true); err != nil {
		return ctrl.Result{}, err
	}
	status := &platformv1.HostMaintenanceStatus{Phase: platformv1.MaintenancePhaseEntering, StartedAt: metav1.NewTime(facts.Now)}
	if err := r.setStatus(ctx, host, status, metav1.ConditionFalse, platformv1.ReasonEnteringMaintenance, "the checks passed; cordoning the Node"); err != nil {
		return ctrl.Result{}, err
	}
	r.event(host, corev1.EventTypeNormal, platformv1.ReasonEnteringMaintenance, "the checks passed, the host enters maintenance")
	return ctrl.Result{Requeue: true}, nil
}

// facts reads what the checks need, live from the API server for the
// Hosts, so two hosts that ask together never both pass.
func (r *MaintenanceReconciler) facts(ctx context.Context, host platformv1.Host) (maintenanceFacts, error) {
	f := maintenanceFacts{Host: host, Now: r.now()}
	var hosts platformv1.HostList
	if err := r.reader().List(ctx, &hosts); err != nil {
		return f, err
	}
	f.Hosts = hosts.Items
	var nodes corev1.NodeList
	if err := r.reader().List(ctx, &nodes); err != nil {
		return f, err
	}
	f.Nodes = nodes.Items
	if node, ok := findNode(nodes.Items, host.Name); ok {
		f.Node = &node
	}
	var clusters platformv1.ClusterList
	if err := r.Client.List(ctx, &clusters); err != nil && !meta.IsNoMatchError(err) {
		return f, err
	}
	f.Applying = slices.ContainsFunc(clusters.Items, func(c platformv1.Cluster) bool { return release.Pending(c, r.Release) })
	// Live, like the Hosts: a roll checks the Hosts the same way before it
	// starts.
	var installed platformv1.AddonList
	if err := r.reader().List(ctx, &installed); err != nil && !meta.IsNoMatchError(err) {
		return f, err
	}
	defs := r.Addons
	if defs == nil {
		defs = addons.Known()
	}
	f.Rolling = addons.MaintenanceBlockers(defs, installed.Items, f.Now)
	var err error
	if f.VMIs, err = vmisOn(ctx, r.Client, host.Name); err != nil {
		return f, err
	}
	if f.VMs, err = listKind(ctx, r.Client, vmGVK); err != nil {
		return f, err
	}
	ceph, err := r.cephFacts(ctx, host, f.Node)
	if err != nil {
		f.CephError = err.Error()
	}
	f.Ceph = ceph
	return f, nil
}

func (r *MaintenanceReconciler) cephFacts(ctx context.Context, host platformv1.Host, node *corev1.Node) (*maintenanceCeph, error) {
	present, err := cephPresent(ctx, r.Client)
	if err != nil || !present {
		return nil, err
	}
	ceph := r.ceph(host.Name)
	raw, err := ceph.run(ctx, "status", "--format", "json")
	if err != nil {
		return nil, err
	}
	report, err := parseCephStatus(raw)
	if err != nil {
		return nil, err
	}
	var status struct {
		Health struct {
			Checks map[string]json.RawMessage `json:"checks"`
		} `json:"health"`
	}
	if err := json.Unmarshal(raw, &status); err != nil {
		return nil, fmt.Errorf("parse ceph status: %w", err)
	}
	quorum, count, err := parseQuorum(raw)
	if err != nil {
		return nil, err
	}
	out := &maintenanceCeph{Report: report, Quorum: quorum, MonmapCount: count}
	for check := range status.Health.Checks {
		out.Checks = append(out.Checks, check)
	}
	slices.Sort(out.Checks)
	if out.Tree, err = ceph.tree(ctx); err != nil {
		return nil, err
	}
	rawPools, err := ceph.run(ctx, "osd", "pool", "ls", "detail", "--format", "json")
	if err != nil {
		return nil, err
	}
	if out.Pools, err = parsePools(rawPools); err != nil {
		return nil, err
	}
	target := targetOf(host.Name, &host, node)
	out.CrushHost = target.CrushHost
	mons, err := monsOn(ctx, r.Client, target)
	if err != nil {
		return nil, err
	}
	for _, mon := range mons {
		out.Mons = append(out.Mons, monName(mon.Labels, mon.Name))
	}
	return out, nil
}

func monName(labels map[string]string, deployment string) string {
	return cmpOr(labels["ceph_daemon_id"], labels["mon"], strings.TrimPrefix(deployment, rookMonApp+"-"))
}

// maintenanceCephClient runs ceph commands for the maintenance of a host,
// preferably in a rook-ceph-operator pod on another host: the drain evicts
// the one on the host.
type maintenanceCephClient struct {
	client client.Client
	exec   execFunc
	host   string
}

func (r *MaintenanceReconciler) ceph(host string) maintenanceCephClient {
	return maintenanceCephClient{client: r.Client, exec: r.Exec, host: host}
}

func (m maintenanceCephClient) run(ctx context.Context, args ...string) ([]byte, error) {
	var pods corev1.PodList
	if err := m.client.List(ctx, &pods, client.InNamespace(storageNamespace), client.MatchingLabels{"app": rookOperatorContainer}); err != nil {
		return nil, err
	}
	running := slices.DeleteFunc(pods.Items, func(pod corev1.Pod) bool {
		return pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil
	})
	slices.SortStableFunc(running, func(a, b corev1.Pod) int {
		switch {
		case a.Spec.NodeName == m.host && b.Spec.NodeName != m.host:
			return 1
		case a.Spec.NodeName != m.host && b.Spec.NodeName == m.host:
			return -1
		}
		return 0
	})
	if len(running) == 0 {
		return nil, fmt.Errorf("no running rook-ceph-operator pod in %s", storageNamespace)
	}
	command := append(append([]string{"ceph"}, args...), "--connect-timeout=10", rookConfFlag)
	return m.exec(ctx, storageNamespace, running[0].Name, rookOperatorContainer, command)
}

func (m maintenanceCephClient) tree(ctx context.Context) (crushTree, error) {
	raw, err := m.run(ctx, "osd", "tree", "--format", "json")
	if err != nil {
		return crushTree{}, err
	}
	return parseCrushTree(raw)
}

// nooutOSDs reads which OSDs carry their own noout flag (ceph osd
// add-noout): ceph osd dump lists it in the state of the OSD.
func (m maintenanceCephClient) nooutOSDs(ctx context.Context) ([]int32, error) {
	raw, err := m.run(ctx, "osd", "dump", "--format", "json")
	if err != nil {
		return nil, err
	}
	return parseNoOutOSDs(raw)
}

func parseNoOutOSDs(raw []byte) ([]int32, error) {
	var dump struct {
		OSDs []struct {
			OSD   int32    `json:"osd"`
			State []string `json:"state"`
		} `json:"osds"`
	}
	if err := json.Unmarshal(raw, &dump); err != nil {
		return nil, fmt.Errorf("parse ceph osd dump: %w", err)
	}
	var out []int32
	for _, osd := range dump.OSDs {
		if slices.Contains(osd.State, "noout") {
			out = append(out, osd.OSD)
		}
	}
	return out, nil
}

func osdNames(ids []int32) []string {
	names := make([]string, 0, len(ids))
	for _, id := range ids {
		names = append(names, "osd."+strconv.Itoa(int(id)))
	}
	return names
}

// setNoOut sets (or clears) the noout flag of each OSD that lacks (or has)
// it.
func (m maintenanceCephClient) setNoOut(ctx context.Context, ids []int32, set bool) error {
	if len(ids) == 0 {
		return nil
	}
	flagged, err := m.nooutOSDs(ctx)
	if err != nil {
		return err
	}
	var change []int32
	for _, id := range ids {
		if slices.Contains(flagged, id) != set {
			change = append(change, id)
		}
	}
	if len(change) == 0 {
		return nil
	}
	verb := "rm-noout"
	if set {
		verb = "add-noout"
	}
	_, err = m.run(ctx, append([]string{"osd", verb}, osdNames(change)...)...)
	return err
}

func hostOSDIDs(tree crushTree, crushHost string) []int32 {
	var ids []int32
	for _, osd := range tree.osds(crushHost) {
		ids = append(ids, int32(osd.ID))
	}
	return ids
}

func mergeIDs(a, b []int32) []int32 {
	out := slices.Clone(a)
	for _, id := range b {
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// ensureNoOut records the OSDs of the host in status.maintenance first,
// then sets their noout flag. A new OSD of the host joins the list.
func (r *MaintenanceReconciler) ensureNoOut(ctx context.Context, host *platformv1.Host, node *corev1.Node, reason, message string, conditionStatus metav1.ConditionStatus) ([]int32, error) {
	present, err := cephPresent(ctx, r.Client)
	if err != nil || !present {
		return nil, err
	}
	ceph := r.ceph(host.Name)
	tree, err := ceph.tree(ctx)
	if err != nil {
		return nil, err
	}
	target := targetOf(host.Name, host, node)
	ids := mergeIDs(host.Status.Maintenance.NoOutOSDs, hostOSDIDs(tree, target.CrushHost))
	if !slices.Equal(ids, host.Status.Maintenance.NoOutOSDs) {
		status := host.Status.Maintenance.DeepCopy()
		status.NoOutOSDs = ids
		if err := r.setStatus(ctx, host, status, conditionStatus, reason, message); err != nil {
			return nil, err
		}
	}
	return ids, ceph.setNoOut(ctx, ids, true)
}

// enter takes one more step into the maintenance and reports the progress.
func (r *MaintenanceReconciler) enter(ctx context.Context, host *platformv1.Host) (ctrl.Result, error) {
	status := host.Status.Maintenance.DeepCopy()
	if status.Phase != platformv1.MaintenancePhaseEntering {
		// The maintenance was asked for again while the host left it: the
		// host never stopped being out of service, so it enters again
		// without the checks (no other host could start one meanwhile).
		status.Phase = platformv1.MaintenancePhaseEntering
		status.StartedAt = metav1.NewTime(r.now())
		status.LeavingAt = nil
		status.EnteredAt = nil
		if err := r.setStatus(ctx, host, status, metav1.ConditionFalse, platformv1.ReasonEnteringMaintenance, "asked for again while leaving; cordoning the Node"); err != nil {
			return ctrl.Result{}, err
		}
	}
	var node corev1.Node
	if err := r.reader().Get(ctx, client.ObjectKey{Name: host.Name}, &node); err != nil {
		if apierrors.IsNotFound(err) {
			return requeueAfter(maintenanceStepInterval, r.setStatus(ctx, host, status, metav1.ConditionFalse, platformv1.ReasonEnteringMaintenance, "waiting: the host has no Node"))
		}
		return ctrl.Result{}, err
	}
	if err := setUnschedulable(ctx, r.Client, host.Name, true); err != nil {
		return ctrl.Result{}, err
	}
	progress := []string{"Node cordoned"}
	ids, err := r.ensureNoOut(ctx, host, &node, platformv1.ReasonEnteringMaintenance, "Node cordoned; setting noout", metav1.ConditionFalse)
	if err != nil {
		return requeueAfter(maintenanceStepInterval, r.setStatus(ctx, host, host.Status.Maintenance, metav1.ConditionFalse, platformv1.ReasonEnteringMaintenance, "Node cordoned; waiting to set noout: "+err.Error()))
	}
	status = host.Status.Maintenance.DeepCopy()
	if len(ids) > 0 {
		progress = append(progress, "noout on "+strings.Join(osdNames(ids), ", "))
	}
	vms, err := r.moveVMs(ctx, host.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	if vms.left > 0 {
		progress = append(progress, fmt.Sprintf("VMs left %d: %s", vms.left, strings.Join(vms.notes, ", ")))
		return requeueAfter(maintenanceStepInterval, r.setStatus(ctx, host, status, metav1.ConditionFalse, platformv1.ReasonEnteringMaintenance, strings.Join(progress, "; ")))
	}
	left, err := drainNode(ctx, r.Client, host.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(left) > 0 {
		progress = append(progress, "VMs left 0", fmt.Sprintf("pods left %d (evictions wait for PodDisruptionBudgets): %s", len(left), strings.Join(firstN(left, 10), ", ")))
		return requeueAfter(maintenanceStepInterval, r.setStatus(ctx, host, status, metav1.ConditionFalse, platformv1.ReasonEnteringMaintenance, strings.Join(progress, "; ")))
	}
	now := metav1.NewTime(r.now())
	status.Phase = platformv1.MaintenancePhaseInMaintenance
	status.EnteredAt = &now
	status.Migrated = vms.migrated
	message := inMaintenanceMessage(*status)
	if err := r.setStatus(ctx, host, status, metav1.ConditionTrue, platformv1.ReasonInMaintenance, message); err != nil {
		return ctrl.Result{}, err
	}
	r.event(host, corev1.EventTypeNormal, platformv1.ReasonInMaintenance, message)
	return ctrl.Result{RequeueAfter: maintenanceHoldInterval}, nil
}

func inMaintenanceMessage(status platformv1.HostMaintenanceStatus) string {
	parts := []string{"Node cordoned and drained"}
	if len(status.NoOutOSDs) > 0 {
		parts = append(parts, "noout on "+strings.Join(osdNames(status.NoOutOSDs), ", "))
	}
	parts = append(parts, countOf(int(status.Migrated), "VM")+" live-migrated")
	if status.EnteredAt != nil {
		parts = append(parts, fmt.Sprintf("entered in %s", status.EnteredAt.Sub(status.StartedAt.Time).Round(time.Second)))
	}
	return strings.Join(parts, "; ")
}

// requeueAfter asks for the next step after the interval, or at once with
// the error.
func requeueAfter(after time.Duration, err error) (ctrl.Result, error) {
	if err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: after}, nil
}

// countOf is "1 VM", "0 VMs", "2 VMs".
func countOf(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

func firstN(values []string, n int) []string {
	if len(values) <= n {
		return values
	}
	return append(slices.Clone(values[:n]), fmt.Sprintf("and %d more", len(values)-n))
}

// vmMove is the state of the VMs of a host that enters maintenance.
type vmMove struct {
	left     int
	migrated int32
	notes    []string
}

// moveVMs live-migrates each VM of the host with a
// VirtualMachineInstanceMigration, one per VM at a time and up to
// maintenanceMigrationAttempts, and stops a VM that cannot migrate when its
// VirtualMachine allows the shutdown; KubeVirt starts it again on another
// host. A VM that can do neither waits for an admin.
func (r *MaintenanceReconciler) moveVMs(ctx context.Context, name string) (vmMove, error) {
	var move vmMove
	instances, err := vmisOn(ctx, r.Client, name)
	if err != nil {
		return move, err
	}
	migrations, err := r.migrations(ctx, name)
	if err != nil {
		return move, err
	}
	for _, migration := range migrations {
		if phase, _, _ := unstructured.NestedString(migration.Object, "status", "phase"); phase == "Succeeded" {
			move.migrated++
		}
	}
	if len(instances) == 0 {
		return move, nil
	}
	vms, err := listKind(ctx, r.Client, vmGVK)
	if err != nil {
		return move, err
	}
	move.left = len(instances)
	for _, instance := range instances {
		ref := instance.GetNamespace() + "/" + instance.GetName()
		mine := slices.DeleteFunc(slices.Clone(migrations), func(migration unstructured.Unstructured) bool {
			vmi, _, _ := unstructured.NestedString(migration.Object, "spec", "vmiName")
			return migration.GetNamespace() != instance.GetNamespace() || vmi != instance.GetName()
		})
		failed, active := 0, false
		for _, migration := range mine {
			switch phase, _, _ := unstructured.NestedString(migration.Object, "status", "phase"); phase {
			case "Failed":
				failed++
			case "Succeeded":
			default:
				active = true
			}
		}
		migratable, reason := liveMigratable(instance)
		switch {
		case active:
			move.notes = append(move.notes, ref+" migrating")
		case migratable && failed >= maintenanceMigrationAttempts:
			move.notes = append(move.notes, fmt.Sprintf("%s: %d migrations failed (see kubectl -n %s get vmim -l %s=%s; delete the failed ones to try again)", ref, failed, instance.GetNamespace(), MaintenanceHostLabel, name))
		case migrating(instance):
			move.notes = append(move.notes, ref+" migrating (a migration that the operator did not start)")
		case migratable:
			if err := r.migrate(ctx, name, instance); err != nil {
				if !apierrors.IsInvalid(err) && !apierrors.IsBadRequest(err) && !apierrors.IsForbidden(err) && !apierrors.IsConflict(err) {
					return move, err
				}
				move.notes = append(move.notes, fmt.Sprintf("%s: KubeVirt refused the migration: %v", ref, err))
				continue
			}
			move.notes = append(move.notes, fmt.Sprintf("%s migrating (attempt %d)", ref, failed+1))
		case allowsShutdown(vms, instance.GetNamespace(), instance.GetName()):
			if err := r.stopVM(ctx, instance); err != nil {
				return move, err
			}
			move.notes = append(move.notes, ref+" cannot live-migrate and allows a shutdown: stopping it, KubeVirt starts it on another host")
		default:
			move.notes = append(move.notes, fmt.Sprintf("%s cannot live-migrate (%s) and lacks %s=true: annotate its VirtualMachine, move it yourself, or set spec.maintenance to false", ref, reason, allowShutdownAnnotation))
		}
	}
	return move, nil
}

// migrating tells whether KubeVirt migrates the VMI now, also by a
// migration that the operator did not start.
func migrating(instance unstructured.Unstructured) bool {
	state, ok, _ := unstructured.NestedMap(instance.Object, "status", "migrationState")
	if !ok {
		return false
	}
	completed, _ := state["completed"].(bool)
	failed, _ := state["failed"].(bool)
	_, started := state["startTimestamp"]
	return started && !completed && !failed
}

func (r *MaintenanceReconciler) migrations(ctx context.Context, name string) ([]unstructured.Unstructured, error) {
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(vmimGVK.GroupVersion().WithKind(vmimGVK.Kind + "List"))
	err := r.Client.List(ctx, &list, client.MatchingLabels{MaintenanceHostLabel: name})
	if meta.IsNoMatchError(err) {
		return nil, nil
	}
	return list.Items, err
}

func (r *MaintenanceReconciler) migrate(ctx context.Context, name string, instance unstructured.Unstructured) error {
	migration := &unstructured.Unstructured{}
	migration.SetGroupVersionKind(vmimGVK)
	migration.SetNamespace(instance.GetNamespace())
	migration.SetGenerateName("maintenance-" + truncate(name, 40) + "-")
	migration.SetLabels(map[string]string{MaintenanceHostLabel: name})
	if err := unstructured.SetNestedField(migration.Object, instance.GetName(), "spec", "vmiName"); err != nil {
		return err
	}
	return r.Client.Create(ctx, migration)
}

func truncate(value string, n int) string {
	if len(value) <= n {
		return value
	}
	return value[:n]
}

// stopVM deletes the virt-launcher pods of the VMI, for a VM that allows a
// shutdown.
func (r *MaintenanceReconciler) stopVM(ctx context.Context, instance unstructured.Unstructured) error {
	var pods corev1.PodList
	if err := r.Client.List(ctx, &pods, client.InNamespace(instance.GetNamespace()), client.MatchingLabels{vmNameLabel: instance.GetName()}); err != nil {
		return err
	}
	for _, pod := range pods.Items {
		if pod.DeletionTimestamp != nil {
			continue
		}
		if err := client.IgnoreNotFound(r.Client.Delete(ctx, &pod)); err != nil {
			return err
		}
	}
	return nil
}

// vmisOn lists the VMIs that run on the Node name and have not finished.
func vmisOn(ctx context.Context, c client.Client, name string) ([]unstructured.Unstructured, error) {
	instances, err := listKind(ctx, c, vmiGVK)
	if err != nil {
		return nil, err
	}
	var out []unstructured.Unstructured
	for _, instance := range instances {
		node, _, _ := unstructured.NestedString(instance.Object, "status", "nodeName")
		phase, _, _ := unstructured.NestedString(instance.Object, "status", "phase")
		if node == name && phase != "Succeeded" && phase != "Failed" {
			out = append(out, instance)
		}
	}
	return out, nil
}

// hold keeps a host in maintenance: cordoned, drained, and noout on its
// OSDs. An admin who uncordons it by hand gets the cordon back; to end the
// maintenance, set spec.maintenance to false. The scheduler binds the pods
// that wait for the host (the Rook monitor and OSDs, pinned to it and
// Pending since the drain) within the second the Node is schedulable, and
// the cordon does not stop them, so the host is drained again: otherwise it
// runs its monitor and OSDs while its status says drained, and a power-off
// then stops them without warning.
func (r *MaintenanceReconciler) hold(ctx context.Context, host *platformv1.Host) (ctrl.Result, error) {
	var node corev1.Node
	err := r.reader().Get(ctx, client.ObjectKey{Name: host.Name}, &node)
	switch {
	case apierrors.IsNotFound(err):
		return ctrl.Result{RequeueAfter: maintenanceHoldInterval}, nil
	case err != nil:
		return ctrl.Result{}, err
	}
	if !node.Spec.Unschedulable {
		if err := setUnschedulable(ctx, r.Client, host.Name, true); err != nil {
			return ctrl.Result{}, err
		}
		r.event(host, corev1.EventTypeWarning, "Recordoned", "the Node of a host in maintenance was uncordoned; set spec.maintenance to false to end the maintenance")
	}
	left, err := drainNode(ctx, r.Client, host.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	interval := maintenanceHoldInterval
	message := inMaintenanceMessage(*host.Status.Maintenance)
	if len(left) > 0 {
		interval = maintenanceStepInterval
		message += fmt.Sprintf("; pods started on the host while it was uncordoned, draining them again (left %d): %s", len(left), strings.Join(firstN(left, 10), ", "))
	}
	if _, err := r.ensureNoOut(ctx, host, &node, platformv1.ReasonInMaintenance, message, metav1.ConditionTrue); err != nil {
		return requeueAfter(interval, r.setStatus(ctx, host, host.Status.Maintenance, metav1.ConditionTrue, platformv1.ReasonInMaintenance, message+"; cannot check the noout flags: "+err.Error()))
	}
	return requeueAfter(interval, r.setStatus(ctx, host, host.Status.Maintenance, metav1.ConditionTrue, platformv1.ReasonInMaintenance, message))
}

// leave brings the host back: it stops the migrations it started, uncordons
// the Node, clears noout once the OSDs of the host are up (earlier, Ceph
// would mark them out at once: they are down longer than
// mon_osd_down_out_interval), and waits for the monitors of the host and
// every PG.
func (r *MaintenanceReconciler) leave(ctx context.Context, host *platformv1.Host) (ctrl.Result, error) {
	status := host.Status.Maintenance.DeepCopy()
	if status.Phase != platformv1.MaintenancePhaseLeaving {
		now := metav1.NewTime(r.now())
		status.Phase = platformv1.MaintenancePhaseLeaving
		status.LeavingAt = &now
		if err := r.setStatus(ctx, host, status, metav1.ConditionTrue, platformv1.ReasonLeavingMaintenance, "uncordoning the Node"); err != nil {
			return ctrl.Result{}, err
		}
		r.event(host, corev1.EventTypeNormal, platformv1.ReasonLeavingMaintenance, "the host leaves maintenance")
	}
	migrations, err := r.migrations(ctx, host.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	for _, migration := range migrations {
		if err := client.IgnoreNotFound(r.Client.Delete(ctx, &migration)); err != nil {
			return ctrl.Result{}, err
		}
	}
	var node *corev1.Node
	var current corev1.Node
	err = r.reader().Get(ctx, client.ObjectKey{Name: host.Name}, &current)
	switch {
	case err == nil:
		node = &current
		if current.Spec.Unschedulable {
			canaries, err := monFailoverCanaries(ctx, r.Client)
			if err != nil {
				return ctrl.Result{}, err
			}
			if len(canaries) > 0 {
				return requeueAfter(maintenanceStepInterval, r.setStatus(ctx, host, host.Status.Maintenance, metav1.ConditionTrue, platformv1.ReasonLeavingMaintenance, fmt.Sprintf("waiting for Rook to end its failover of a monitor (%s) before the uncordon: the host would take the new monitor and Rook would replace the monitor of the host", strings.Join(canaries, ", "))))
			}
		}
		if err := setUnschedulable(ctx, r.Client, host.Name, false); err != nil {
			return ctrl.Result{}, err
		}
	case !apierrors.IsNotFound(err):
		return ctrl.Result{}, err
	}
	waiting := func(message string) (ctrl.Result, error) {
		return requeueAfter(maintenanceStepInterval, r.setStatus(ctx, host, host.Status.Maintenance, metav1.ConditionTrue, platformv1.ReasonLeavingMaintenance, "Node uncordoned; "+message))
	}
	present, err := cephPresent(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	if present {
		done, message, err := r.leaveCeph(ctx, host, node)
		if err != nil {
			return waiting("waiting for Ceph: " + err.Error())
		}
		if !done {
			return waiting(message)
		}
	}
	finished := host.Status.Maintenance
	message := "left maintenance"
	if finished.LeavingAt != nil {
		message += fmt.Sprintf(" in %s", r.now().Sub(finished.LeavingAt.Time).Round(time.Second))
		if finished.EnteredAt != nil {
			message += fmt.Sprintf(" after %s in maintenance", finished.LeavingAt.Sub(finished.EnteredAt.Time).Round(time.Second))
		}
	}
	if present {
		message += "; Ceph is back: OSDs up, monitors in quorum, every PG active+clean"
	}
	if err := r.setStatus(ctx, host, nil, metav1.ConditionFalse, platformv1.ReasonNotInMaintenance, message); err != nil {
		return ctrl.Result{}, err
	}
	r.event(host, corev1.EventTypeNormal, platformv1.ReasonNotInMaintenance, message)
	return ctrl.Result{}, ensureMaintenanceFinalizer(ctx, r.Client, host, false)
}

// monFailoverCanaries lists the canary Deployments (rook-ceph-mon-<id>-canary)
// of a monitor failover that Rook runs now. Rook fails over a monitor that
// is out of quorum for about 20 minutes: it scales the monitor to 0 and
// places a canary for its replacement on a host without a monitor. On a
// cluster where only the host in maintenance has none, the canary waits,
// Pending, until Rook gives up after a few minutes and scales the old
// monitor back. Uncordoned in that time, the host takes the canary, and
// Rook replaces the monitor of the host (a new monitor ID and Service IP,
// the CSI configuration rewritten) instead of keeping it.
func monFailoverCanaries(ctx context.Context, c client.Client) ([]string, error) {
	var deployments appsv1.DeploymentList
	if err := c.List(ctx, &deployments, client.InNamespace(storageNamespace)); err != nil {
		return nil, err
	}
	var names []string
	for _, deployment := range deployments.Items {
		if strings.HasPrefix(deployment.Name, rookMonApp+"-") && strings.HasSuffix(deployment.Name, "-canary") {
			names = append(names, deployment.Name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// leaveCeph clears the noout flags once the OSDs of the host are up, then
// waits for its monitors and every PG. It tells whether Ceph is back, and
// what it waits for.
func (r *MaintenanceReconciler) leaveCeph(ctx context.Context, host *platformv1.Host, node *corev1.Node) (bool, string, error) {
	ceph := r.ceph(host.Name)
	tree, err := ceph.tree(ctx)
	if err != nil {
		return false, "", err
	}
	target := targetOf(host.Name, host, node)
	osds := tree.osds(target.CrushHost)
	// Without a Node the host is gone: its OSDs cannot come back, so the
	// flags go at once and Ceph restores the copies elsewhere.
	var down []string
	for _, osd := range osds {
		if !osd.Up {
			down = append(down, fmt.Sprintf("osd.%d", osd.ID))
		}
	}
	if len(down) > 0 && node != nil {
		return false, fmt.Sprintf("waiting for %s of the host to be up before noout is cleared", strings.Join(down, ", ")), nil
	}
	if ids := host.Status.Maintenance.NoOutOSDs; len(ids) > 0 {
		if err := ceph.setNoOut(ctx, ids, false); err != nil {
			return false, "", err
		}
		status := host.Status.Maintenance.DeepCopy()
		status.NoOutOSDs = nil
		if err := r.setStatus(ctx, host, status, metav1.ConditionTrue, platformv1.ReasonLeavingMaintenance, "Node uncordoned; noout cleared on "+strings.Join(osdNames(ids), ", ")); err != nil {
			return false, "", err
		}
	}
	raw, err := ceph.run(ctx, "status", "--format", "json")
	if err != nil {
		return false, "", err
	}
	report, err := parseCephStatus(raw)
	if err != nil {
		return false, "", err
	}
	quorum, _, err := parseQuorum(raw)
	if err != nil {
		return false, "", err
	}
	mons, err := monsOn(ctx, r.Client, target)
	if err != nil {
		return false, "", err
	}
	var waits []string
	for _, mon := range mons {
		if name := monName(mon.Labels, mon.Name); !slices.Contains(quorum, name) {
			waits = append(waits, "mon."+name+" to join the quorum")
		}
	}
	if problem := cephPGProblem(report); problem != "" {
		waits = append(waits, fmt.Sprintf("Ceph to recover (%s; health %s)", strings.TrimPrefix(problem, "ceph: "), report.Health))
	}
	if node == nil {
		return true, "", nil
	}
	if len(waits) > 0 {
		return false, "noout cleared; waiting for " + strings.Join(waits, " and "), nil
	}
	return true, "", nil
}

func (r *MaintenanceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	toHost := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: obj.GetName()}}}
	})
	// One reconcile at a time: the checks of two hosts that ask for a
	// maintenance together must see each other's status.
	return ctrl.NewControllerManagedBy(mgr).
		Named("maintenance").
		For(&platformv1.Host{}).
		Watches(&corev1.Node{}, toHost).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(r)
}
