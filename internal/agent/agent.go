package agent

import (
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/apiserver"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/hostconfig"
	"github.com/cloudyfolks-io/bedrock/internal/maintenance"
	"github.com/cloudyfolks-io/bedrock/internal/pkgmgr"
)

const (
	K0sRestartTimeout = 10 * time.Minute
	K0sRestartPoll    = 5 * time.Second
	FactProbeTimeout  = 10 * time.Second
)

type Deps struct {
	Exec         host.Exec
	Root         string
	Node         string
	Now          func() time.Time
	Interval     time.Duration
	Inventory    func(context.Context, host.Exec, string) (v1alpha1.Inventory, error)
	Apply        func(context.Context, hostconfig.Deps, v1alpha1.HostConfigSpec) []v1alpha1.StepResult
	Guard        func(context.Context, hostconfig.Deps, v1alpha1.HostConfigSpec) error
	Packages     pkgmgr.Manager
	Version      string
	Hostname     func() (string, error)
	DiskSpace    func(string) (host.Space, error)
	HTTP         *http.Client
	K0sTimeout   time.Duration
	K0sPoll      time.Duration
	ProbeTimeout time.Duration
	AuthnOwner   apiserver.Owner
	EtcdEndpoint string
	AdminClient  func(kubeconfig string) (client.Client, error)
	// Stat reads a device of spec.storage.devices; nil is os.Stat.
	Stat func(string) (fs.FileInfo, error)
	// ShutdownSignals announces a shutdown of the host (true) and takes it
	// back (false); nil watches none.
	ShutdownSignals func(context.Context) (<-chan bool, error)
}

func Run(ctx context.Context, c client.WithWatch, deps Deps) error {
	ticker := time.NewTicker(deps.Interval)
	defer ticker.Stop()
	events, stop := ensureWatch(ctx, c, deps.Node)
	defer func() { stop() }()
	if err := removeStaleLeftovers(deps.Root, deps.Now()); err != nil {
		logLine(fmt.Sprintf("stale backup files: %v", err))
	}
	if _, err := ensureHostKey(deps.Root, logLine); err != nil {
		logLine(fmt.Sprintf("host backup key: %v", err))
	}
	if err := host.EnsureK0sShutdownDropIn(ctx, deps.Exec, deps.Root); err != nil {
		logLine(fmt.Sprintf("k0s shutdown drop-in: %v", err))
	}
	var snapshots sync.WaitGroup
	defer snapshots.Wait()
	snapshots.Go(func() { snapshotLoop(ctx, c, deps) })
	snapshots.Go(func() { uncordonAfterBoot(ctx, c, deps.Node) })
	snapshots.Go(func() { watchShutdown(ctx, c, deps) })
	for {
		if err := Tick(ctx, c, deps); err != nil {
			fmt.Fprintf(os.Stderr, "agent: %v\n", err)
		}
		if err := RunUpgrades(ctx, c, deps, Steps()); err != nil {
			fmt.Fprintf(os.Stderr, "agent: upgrade: %v\n", err)
		}
		if err := adoptK0sImages(deps.Root, releaseLists(ctx, c, deps.Root), legacyAirgapVersion(ctx, c, deps)); err != nil {
			fmt.Fprintf(os.Stderr, "agent: image archive: %v\n", err)
		}
		if err := syncHostImages(ctx, deps); err != nil {
			fmt.Fprintf(os.Stderr, "agent: images: %v\n", err)
		}
		if err := checkJoinImages(ctx, deps); err != nil {
			fmt.Fprintf(os.Stderr, "agent: images of the joined bundle: %v\n", err)
		}
		if err := EnableAuthnArgs(ctx, c, deps); err != nil {
			fmt.Fprintf(os.Stderr, "agent: authn flags: %v\n", err)
		}
		if err := ApplyEncryption(ctx, c, deps, func() error { return Report(ctx, c, deps) }); err != nil {
			fmt.Fprintf(os.Stderr, "agent: encryption config: %v\n", err)
		}
		if err := RenewCertificates(ctx, c, deps); err != nil {
			fmt.Fprintf(os.Stderr, "agent: %v\n", err)
		}
		for ready := false; !ready; {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				if events == nil {
					events, stop = ensureWatch(ctx, c, deps.Node)
				}
				ready = true
			case _, open := <-events:
				if open {
					ready = true
				} else {
					stop()
					events, stop = nil, func() {}
				}
			}
		}
	}
}

func snapshotLoop(ctx context.Context, c client.Client, deps Deps) {
	ticker := time.NewTicker(deps.Interval)
	defer ticker.Stop()
	for {
		if err := tidyBackupDir(ctx, c, deps); err != nil {
			fmt.Fprintf(os.Stderr, "agent: backup dir: %v\n", err)
		}
		if err := RunEtcdSnapshots(ctx, c, deps); err != nil {
			fmt.Fprintf(os.Stderr, "agent: etcd snapshot: %v\n", err)
		}
		if err := RunEtcdShip(ctx, c, deps); err != nil {
			fmt.Fprintf(os.Stderr, "agent: etcd ship: %v\n", err)
		}
		if err := RunEtcdDefrag(ctx, c, deps); err != nil {
			fmt.Fprintf(os.Stderr, "agent: etcd defrag: %v\n", err)
		}
		if err := RunEtcdMetrics(ctx, deps); err != nil {
			fmt.Fprintf(os.Stderr, "agent: etcd metrics: %v\n", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func ensureWatch(ctx context.Context, c client.WithWatch, node string) (<-chan struct{}, func()) {
	events, stop, err := watchOwn(ctx, c, node)
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent: %v\n", err)
		return nil, func() {}
	}
	return events, stop
}

func watchOwn(ctx context.Context, c client.WithWatch, name string) (<-chan struct{}, func(), error) {
	selector := client.MatchingFieldsSelector{Selector: fields.OneTermEqualSelector("metadata.name", name)}
	hosts, err := c.Watch(ctx, &v1alpha1.HostList{}, selector)
	if err != nil {
		return nil, nil, err
	}
	configs, err := c.Watch(ctx, &v1alpha1.HostConfigList{}, selector)
	if err != nil {
		hosts.Stop()
		return nil, nil, err
	}
	upgrades, err := c.Watch(ctx, &v1alpha1.NodeUpgradeList{}, client.MatchingFieldsSelector{Selector: fields.OneTermEqualSelector("spec.node", name)})
	if err != nil {
		hosts.Stop()
		configs.Stop()
		return nil, nil, err
	}
	events := make(chan struct{}, 1)
	var forwarding sync.WaitGroup
	forwarding.Add(3)
	forward := func(in <-chan watch.Event) {
		defer forwarding.Done()
		var previous *v1alpha1.Host
		for event := range in {
			host, _ := event.Object.(*v1alpha1.Host)
			skip := event.Type == watch.Modified && onlyReportsChanged(previous, host)
			if host != nil {
				previous = host
			}
			if skip {
				continue
			}
			select {
			case events <- struct{}{}:
			default:
			}
		}
	}
	go forward(hosts.ResultChan())
	go forward(configs.ResultChan())
	go forward(upgrades.ResultChan())
	go func() {
		forwarding.Wait()
		close(events)
	}()
	return events, func() { hosts.Stop(); configs.Stop(); upgrades.Stop() }, nil
}

// onlyReportsChanged is true when a Host changed in nothing but what
// the agent measures and reports itself (inventory, checks, device probes,
// report time, the reboot sentinel) or the reboot checks of the operator.
// The agent never acts on these: its own status write must not wake it
// again, or a value that changes on every read (the free space of /var/lib
// on a busy controller) runs the whole loop back to back (round 5: e2e-0
// wrote its Host every 1.4 s and its agent used more than one core). The
// operator writes the reboot checks every 10 seconds while the host needs
// a reboot, which can last as long as another host stays cordoned.
func onlyReportsChanged(previous, next *v1alpha1.Host) bool {
	if previous == nil || next == nil {
		return false
	}
	a, b := previous.DeepCopy(), next.DeepCopy()
	for _, host := range []*v1alpha1.Host{a, b} {
		host.ResourceVersion = ""
		host.ManagedFields = nil
		host.Status.Inventory = v1alpha1.Inventory{}
		host.Status.Checks = nil
		host.Status.Storage = nil
		host.Status.ReportedAt = nil
		host.Status.RebootRequired = false
		host.Status.RebootGate = nil
		host.Status.RebootPrecheck = nil
	}
	return equality.Semantic.DeepEqual(a, b)
}

type inventoryRead struct {
	Inventory v1alpha1.Inventory
	Err       error
}

func Tick(ctx context.Context, c client.Client, deps Deps) error {
	inventoryErr, writeErr := tick(ctx, c, deps)
	if writeErr != nil {
		return writeErr
	}
	return inventoryErr
}

func Report(ctx context.Context, c client.Client, deps Deps) error {
	_, writeErr := tick(ctx, c, deps)
	return writeErr
}

func tick(ctx context.Context, c client.Client, deps Deps) (inventoryErr, writeErr error) {
	var current v1alpha1.Host
	if err := c.Get(ctx, client.ObjectKey{Name: deps.Node}, &current); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	gathered := bounded(ctx, deps.ProbeTimeout, func(probeCtx context.Context) inventoryRead {
		inv, err := deps.Inventory(probeCtx, deps.Exec, deps.Root)
		return inventoryRead{Inventory: inv, Err: err}
	})
	invErr := gathered.Err
	auditErr := syncAuditFiles(ctx, c, deps, current)
	if auditErr != nil {
		fmt.Fprintf(os.Stderr, "agent: audit files: %v\n", auditErr)
	}
	next := v1alpha1.HostStatus{
		Inventory:    gathered.Inventory,
		Storage:      storageStatus(ctx, deps, current),
		Applied:      current.Status.Applied,
		AgentVersion: deps.Version,
		K0sVersion:   probedK0sVersion(ctx, deps),
		Hostname:     hostname(deps),
		Checks:       hostChecks(ctx, deps),
		Depot:        bounded(ctx, deps.ProbeTimeout, func(probeCtx context.Context) *v1alpha1.DepotStatus { return depotStatus(probeCtx, c, deps) }),
		Restore:      readRestoreMarker(deps.Root),
		Authn:        withAuditMessage(syncAuthnFiles(ctx, c, deps, current), auditErr),
		Encryption:   syncEncryptionStatus(deps, current),
		ReportedAt:   reportTime(current.Status.ReportedAt, deps),
	}
	if invErr != nil {
		next.Inventory = current.Status.Inventory
	}
	var conditions []metav1.Condition
	if current.Spec.Management.Enabled {
		// kured runs on managed hosts only; the operator checks whether the
		// reboot is safe while this is true (status.rebootPrecheck).
		next.RebootRequired = rebootRequired(deps)
		applied, managed, legs := manage(ctx, c, deps, current)
		next.Applied = applied
		conditions = append(conditions, managed, maintain(ctx, deps, current))
		conditions = append(conditions, legsPresence(deps, legs, current.Generation)...)
		conditions = append(conditions, nmstateAvailable(next.Inventory, current))
	} else {
		conditions = append(conditions, condition(v1alpha1.ConditionManagementApplied, metav1.ConditionFalse, "ManagementDisabled", "", current.Generation))
	}
	conditions = append(conditions, importsCondition(deps, current.Generation)...)
	conditions = append(conditions, shipCondition(deps, current.Generation)...)
	next.Conditions = stable(current.Status.Conditions, conditions)
	if err := ApplyStatus(ctx, c, deps.Node, next); err != nil {
		return invErr, err
	}
	return invErr, nil
}

func reportTime(previous *metav1.Time, deps Deps) *metav1.Time {
	now := deps.Now()
	if previous != nil && now.Sub(previous.Time) < deps.Interval/2 && !now.Before(previous.Time) {
		return previous
	}
	reported := metav1.NewTime(now)
	return &reported
}

func manage(ctx context.Context, c client.Client, deps Deps, current v1alpha1.Host) (*v1alpha1.AppliedConfig, metav1.Condition, []v1alpha1.TenantLegSpec) {
	var config v1alpha1.HostConfig
	err := c.Get(ctx, client.ObjectKey{Name: deps.Node}, &config)
	if errors.IsNotFound(err) {
		return current.Status.Applied, condition(v1alpha1.ConditionManagementApplied, metav1.ConditionFalse, "NoHostConfig", "no HostConfig for this host yet", current.Generation), nil
	}
	if err != nil {
		return current.Status.Applied, condition(v1alpha1.ConditionManagementApplied, metav1.ConditionFalse, "ReadFailed", err.Error(), current.Generation), nil
	}
	applied := current.Status.Applied
	hostDeps := hostconfig.Deps{Exec: deps.Exec, Root: deps.Root, Packages: deps.Packages}
	if applied == nil || applied.Generation != config.Generation || hostconfig.Failed(applied.Steps) {
		steps := deps.Apply(ctx, hostDeps, config.Spec)
		applied = &v1alpha1.AppliedConfig{Generation: config.Generation, Steps: steps}
	} else if err := deps.Guard(ctx, hostDeps, config.Spec); err != nil {
		return applied, condition(v1alpha1.ConditionManagementApplied, metav1.ConditionFalse, "GuardFailed", err.Error(), current.Generation), config.Spec.TenantLegs
	}
	if hostconfig.Failed(applied.Steps) {
		return applied, condition(v1alpha1.ConditionManagementApplied, metav1.ConditionFalse, "StepFailed", firstFailure(applied.Steps), current.Generation), config.Spec.TenantLegs
	}
	return applied, condition(v1alpha1.ConditionManagementApplied, metav1.ConditionTrue, "Applied", "", current.Generation), config.Spec.TenantLegs
}

// nmstateAvailable tells, on a managed host, whether the nmstate handler
// runs: the operator labels the Node from the inventory, and the handler
// is scheduled only where NetworkManager is active.
func nmstateAvailable(inventory v1alpha1.Inventory, current v1alpha1.Host) metav1.Condition {
	if inventory.NetworkManager {
		return condition(v1alpha1.ConditionNMStateAvailable, metav1.ConditionTrue, "NetworkManagerActive", "", current.Generation)
	}
	message := "NetworkManager.service is not active on this host, so the nmstate handler does not run here and NodeNetworkConfigurationPolicies are not applied to it. Install and enable NetworkManager to use them"
	if current.Spec.Network.NMState != nil {
		message = "spec.network.nmstate is set, but " + message
	}
	return condition(v1alpha1.ConditionNMStateAvailable, metav1.ConditionFalse, "NetworkManagerInactive", message, current.Generation)
}

func legsPresence(deps Deps, legs []v1alpha1.TenantLegSpec, generation int64) []metav1.Condition {
	if len(legs) == 0 {
		return nil
	}
	var missing []string
	for _, leg := range legs {
		if _, err := os.Stat(filepath.Join(deps.Root, "sys", "class", "net", leg.Interface)); err != nil {
			missing = append(missing, leg.Interface)
		}
	}
	if len(missing) > 0 {
		return []metav1.Condition{condition(v1alpha1.ConditionTenantLegsPresent, metav1.ConditionFalse, "LegInterfaceMissing", strings.Join(missing, ","), generation)}
	}
	return []metav1.Condition{condition(v1alpha1.ConditionTenantLegsPresent, metav1.ConditionTrue, "Present", "", generation)}
}

func maintain(ctx context.Context, deps Deps, current v1alpha1.Host) metav1.Condition {
	if current.Spec.MaintenanceWindow == "" {
		return condition(v1alpha1.ConditionRebootPending, metav1.ConditionFalse, "NoWindow", "", current.Generation)
	}
	window, err := maintenance.Parse(current.Spec.MaintenanceWindow)
	if err != nil {
		return condition(v1alpha1.ConditionRebootPending, metav1.ConditionFalse, "InvalidWindow", err.Error(), current.Generation)
	}
	if !window.Open(deps.Now()) {
		return keepOrFalse(current, v1alpha1.ConditionRebootPending, "WindowClosed")
	}
	if err := deps.Packages.SecurityUpdate(ctx); err != nil {
		return condition(v1alpha1.ConditionRebootPending, metav1.ConditionFalse, "UpdateFailed", err.Error(), current.Generation)
	}
	reboot, err := deps.Packages.RebootRequired(ctx)
	if err != nil {
		return condition(v1alpha1.ConditionRebootPending, metav1.ConditionFalse, "ProbeFailed", err.Error(), current.Generation)
	}
	if !reboot {
		return condition(v1alpha1.ConditionRebootPending, metav1.ConditionFalse, "None", "", current.Generation)
	}
	if err := pkgmgr.TouchSentinel(deps.Root); err != nil {
		return condition(v1alpha1.ConditionRebootPending, metav1.ConditionTrue, "SentinelFailed", err.Error(), current.Generation)
	}
	return condition(v1alpha1.ConditionRebootPending, metav1.ConditionTrue, "SecurityUpdate", "reboot handed to kured", current.Generation)
}

// rebootRequired tells whether the sentinel of kured exists. A read error
// counts as no reboot: the operator then makes no reboot check, and kured's
// sentinel command reports no reboot without a check.
func rebootRequired(deps Deps) bool {
	required, err := pkgmgr.SentinelExists(deps.Root)
	if err != nil {
		logLine(fmt.Sprintf("reboot sentinel: %v", err))
	}
	return required
}

func keepOrFalse(current v1alpha1.Host, conditionType, reason string) metav1.Condition {
	for _, c := range current.Status.Conditions {
		if c.Type == conditionType && c.Status == metav1.ConditionTrue {
			return c
		}
	}
	return condition(conditionType, metav1.ConditionFalse, reason, "", current.Generation)
}

func stable(existing, next []metav1.Condition) []metav1.Condition {
	settled := make([]metav1.Condition, 0, len(next))
	for _, cond := range next {
		settled = append(settled, reuseTransition(existing, cond))
	}
	return settled
}

func reuseTransition(existing []metav1.Condition, cond metav1.Condition) metav1.Condition {
	for _, old := range existing {
		if old.Type == cond.Type && old.Status == cond.Status && old.Reason == cond.Reason {
			cond.LastTransitionTime = old.LastTransitionTime
			return cond
		}
	}
	return cond
}

func firstFailure(steps []v1alpha1.StepResult) string {
	for _, s := range steps {
		if s.State == hostconfig.StateFailed {
			return s.Name + ": " + s.Message
		}
	}
	return ""
}

func condition(conditionType string, status metav1.ConditionStatus, reason, message string, generation int64) metav1.Condition {
	return metav1.Condition{Type: conditionType, Status: status, Reason: reason, Message: message, ObservedGeneration: generation, LastTransitionTime: metav1.Now()}
}
