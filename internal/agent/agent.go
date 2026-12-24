package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/apiserver"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/hostruntime"
)

// clusterWatchRetry is how long the agent waits before it watches the
// Cluster again after the watch ended or was refused.
var clusterWatchRetry = platformv1.AgentReportInterval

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
	Inventory    func(context.Context, host.Exec, string) (platformv1.Inventory, error)
	Apply        func(context.Context, hostruntime.Deps, hostruntime.Config) []platformv1.StepResult
	Guard        func(context.Context, hostruntime.Deps, hostruntime.Config) error
	KeepGuard    func(context.Context, hostruntime.Deps) error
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
	// IOLimits holds the disk limits between their loop and the Host status.
	IOLimits *IOLimits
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
	if deps.IOLimits == nil {
		deps.IOLimits = &IOLimits{}
	}
	var background sync.WaitGroup
	defer background.Wait()
	background.Go(func() { snapshotLoop(ctx, c, deps) })
	background.Go(func() { uncordonAfterBoot(ctx, c, deps.Node) })
	background.Go(func() { watchShutdown(ctx, c, deps) })
	background.Go(func() { rolloutLoop(ctx, deps) })
	background.Go(func() { ioLimitLoop(ctx, c, deps, ioLimitInterval) })
	for {
		if err := Tick(ctx, c, deps); err != nil {
			fmt.Fprintf(os.Stderr, "agent: %v\n", err)
		}
		if err := adoptK0sImages(deps.Root, releaseLists(deps.Root)); err != nil {
			fmt.Fprintf(os.Stderr, "agent: image archive: %v\n", err)
		}
		// Before the sync, which would import again what a cut-off run removed.
		if err := PruneImages(ctx, c, deps); err != nil {
			fmt.Fprintf(os.Stderr, "agent: old images: %v\n", err)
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

// rolloutLoop runs beside the agent loop: an apply can take minutes, and the
// heartbeat, the certificates and the host files must not wait for it.
func rolloutLoop(ctx context.Context, deps Deps) {
	ticker := time.NewTicker(deps.Interval)
	defer ticker.Stop()
	rollout := &CoreRollout{Log: logLine}
	for {
		if err := rollout.Run(ctx, deps); err != nil {
			fmt.Fprintf(os.Stderr, "agent: release %s: %v\n", deps.Version, err)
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

// watchOwn signals every change of the Host of this node that the agent did
// not make itself, and every change of the spec of the Cluster. It ends with
// the watch of the Host. A watch of the Cluster that ends or is refused, as
// under access rules of an older release, is tried again: the agent reads the
// Cluster at each interval meanwhile.
func watchOwn(ctx context.Context, c client.WithWatch, name string) (<-chan struct{}, func(), error) {
	selector := client.MatchingFieldsSelector{Selector: fields.OneTermEqualSelector("metadata.name", name)}
	hosts, err := c.Watch(ctx, &platformv1.HostList{}, selector)
	if err != nil {
		return nil, nil, err
	}
	clusterCtx, cancel := context.WithCancel(ctx)
	clusters := watchCluster(clusterCtx, c)
	events := make(chan struct{}, 1)
	forward := func(in <-chan watch.Event, quiet func(watch.Event) bool) {
		for event := range in {
			if quiet(event) {
				continue
			}
			select {
			case events <- struct{}{}:
			default:
			}
		}
	}
	var forwarding sync.WaitGroup
	forwarding.Go(func() {
		defer cancel()
		forward(hosts.ResultChan(), ownReportFilter())
	})
	forwarding.Go(func() {
		for {
			if clusters != nil {
				release := context.AfterFunc(clusterCtx, clusters.Stop)
				forward(clusters.ResultChan(), statusOnlyFilter())
				release()
				clusters.Stop()
			}
			select {
			case <-clusterCtx.Done():
				return
			case <-time.After(clusterWatchRetry):
			}
			clusters = watchCluster(clusterCtx, c)
		}
	})
	go func() {
		forwarding.Wait()
		close(events)
	}()
	return events, func() { hosts.Stop(); cancel() }, nil
}

// clusterWatchRefused keeps the log to one line while the watch of the
// Cluster fails.
var clusterWatchRefused atomic.Bool

// watchCluster returns nil when the Cluster cannot be watched.
func watchCluster(ctx context.Context, c client.WithWatch) watch.Interface {
	selector := client.MatchingFieldsSelector{Selector: fields.OneTermEqualSelector("metadata.name", platformv1.ClusterName)}
	clusters, err := c.Watch(ctx, &platformv1.ClusterList{}, selector)
	if err != nil {
		if ctx.Err() == nil && !clusterWatchRefused.Swap(true) {
			logLine(fmt.Sprintf("watch of the Cluster: %v", err))
		}
		return nil
	}
	clusterWatchRefused.Store(false)
	return clusters
}

func ownReportFilter() func(watch.Event) bool {
	var previous *platformv1.Host
	return func(event watch.Event) bool {
		host, _ := event.Object.(*platformv1.Host)
		quiet := event.Type == watch.Modified && onlyReportsChanged(previous, host)
		if host != nil {
			previous = host
		}
		return quiet
	}
}

// statusOnlyFilter drops the writes of the operator to the status of the
// Cluster: the agent takes only its spec.
func statusOnlyFilter() func(watch.Event) bool {
	var previous int64
	return func(event watch.Event) bool {
		cluster, ok := event.Object.(*platformv1.Cluster)
		if !ok {
			return false
		}
		quiet := event.Type == watch.Modified && cluster.Generation == previous
		previous = cluster.Generation
		return quiet
	}
}

// onlyReportsChanged is true when a Host changed in nothing but what
// the agent measures and reports itself (inventory, checks, device probes,
// report time).
// The agent never acts on these: its own status write must not wake it
// again, or a value that changes on every read (the free space of /var/lib
// on a busy controller) runs the whole loop back to back (round 5: e2e-0
// wrote its Host every 1.4 s and its agent used more than one core).
func onlyReportsChanged(previous, next *platformv1.Host) bool {
	if previous == nil || next == nil {
		return false
	}
	a, b := previous.DeepCopy(), next.DeepCopy()
	for _, host := range []*platformv1.Host{a, b} {
		host.ResourceVersion = ""
		host.ManagedFields = nil
		host.Status.Inventory = platformv1.Inventory{}
		host.Status.Checks = nil
		host.Status.Storage = nil
		host.Status.ReportedAt = nil
		host.Status.OlderImages = nil
		host.Status.OlderImagesInUse = nil
	}
	return equality.Semantic.DeepEqual(a, b)
}

type inventoryRead struct {
	Inventory platformv1.Inventory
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
	var current platformv1.Host
	if err := c.Get(ctx, client.ObjectKey{Name: deps.Node}, &current); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, errors.Join(err, deps.KeepGuard(ctx, hostruntime.Deps{Exec: deps.Exec, Root: deps.Root}))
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
	olderImages, olderInUse := olderImagesStatus(ctx, deps, current.Status)
	next := platformv1.HostStatus{
		Inventory:        gathered.Inventory,
		Storage:          storageStatus(ctx, deps, current),
		Applied:          current.Status.Applied,
		AgentVersion:     deps.Version,
		K0sVersion:       probedK0sVersion(ctx, deps),
		Hostname:         hostname(deps),
		Checks:           hostChecks(ctx, deps),
		Authn:            withAuditMessage(syncAuthnFiles(ctx, c, deps, current), auditErr),
		Encryption:       syncEncryptionStatus(deps, current),
		ReportedAt:       reportTime(current.Status.ReportedAt, deps),
		OlderImages:      olderImages,
		OlderImagesInUse: olderInUse,
	}
	if invErr != nil {
		next.Inventory = current.Status.Inventory
	}
	var conditions []metav1.Condition
	if current.Spec.Management.Enabled {
		applied, managed, legs := manage(ctx, c, deps, current)
		next.Applied = applied
		conditions = append(conditions, managed)
		conditions = append(conditions, legsPresence(deps, legs, current.Generation)...)
	} else {
		conditions = append(conditions, condition(platformv1.ConditionManagementApplied, metav1.ConditionFalse, "ManagementDisabled", trustRegistries(ctx, c, deps), current.Generation))
	}
	conditions = append(conditions, importsCondition(deps, current.Generation)...)
	conditions = append(conditions, shipCondition(deps, current.Generation)...)
	conditions = append(conditions, deps.IOLimits.conditions(current.Status.Conditions, current.Generation)...)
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

// trustRegistries gives a host without management the CA of the registries
// too: nothing on it can be pulled from them otherwise. It returns what went
// wrong.
func trustRegistries(ctx context.Context, c client.Client, deps Deps) string {
	registries, err := hostruntime.Registries(ctx, c)
	if err != nil {
		return "the registry entries are left as they are: " + err.Error()
	}
	if err := host.EnsureTrustedRegistries(deps.Root, registries); err != nil {
		return err.Error()
	}
	return ""
}

// manage keeps the host as the Cluster asks. A Cluster or a list of
// registries that cannot be read says nothing about the host, so the host
// stays as it is: an empty Cluster
// would remove the tenant leg guard. The guard that the host holds is kept.
func manage(ctx context.Context, c client.Client, deps Deps, current platformv1.Host) (*platformv1.AppliedConfig, metav1.Condition, []platformv1.TenantLegSpec) {
	applied := current.Status.Applied
	hostDeps := hostruntime.Deps{Exec: deps.Exec, Root: deps.Root}
	unapplied := func(reason, message string) metav1.Condition {
		return condition(platformv1.ConditionManagementApplied, metav1.ConditionFalse, reason, message, current.Generation)
	}
	leftAlone := func(reason string, err error) (*platformv1.AppliedConfig, metav1.Condition, []platformv1.TenantLegSpec) {
		message := "the host is left as it is: " + err.Error()
		if guardErr := deps.KeepGuard(ctx, hostDeps); guardErr != nil {
			message += "; the tenant leg guard failed: " + guardErr.Error()
		}
		return applied, unapplied(reason, message), nil
	}
	var cluster platformv1.Cluster
	if err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err != nil {
		return leftAlone("ClusterUnreadable", err)
	}
	registries, err := hostruntime.Registries(ctx, c)
	if err != nil {
		return leftAlone("RegistriesUnreadable", err)
	}
	config := hostruntime.Render(cluster)
	config.ContainerdMirrors = append(config.ContainerdMirrors, registries...)
	hash := config.Hash(deps.Version)
	record := filepath.Join(deps.Root, hostRuntimeRecord)
	// A record that cannot be read does not match, so the agent applies.
	recorded, _ := os.ReadFile(record)
	var recordErr error
	if applied == nil || len(applied.Steps) == 0 || hostruntime.Failed(applied.Steps) || string(recorded) != hash {
		applied, recordErr = applyAndRecord(ctx, deps, hostDeps, config, record, hash)
	} else {
		applied = &platformv1.AppliedConfig{Steps: hostruntime.Refresh(ctx, hostDeps, config, applied.Steps)}
		if err := deps.Guard(ctx, hostDeps, config); err != nil {
			return applied, unapplied("GuardFailed", err.Error()), config.TenantLegs
		}
	}
	if hostruntime.Failed(applied.Steps) {
		return applied, unapplied("StepFailed", firstFailure(applied.Steps)), config.TenantLegs
	}
	if recordErr != nil {
		return applied, unapplied("RecordFailed", recordErr.Error()), config.TenantLegs
	}
	return applied, condition(platformv1.ConditionManagementApplied, metav1.ConditionTrue, "Applied", "", current.Generation), config.TenantLegs
}

// applyAndRecord applies config and records its hash on the host. The record
// goes before the apply and comes back only after one without a failed step:
// it lives next to the files that it describes, so a lost status write cannot
// make files of another input look current.
func applyAndRecord(ctx context.Context, deps Deps, hostDeps hostruntime.Deps, config hostruntime.Config, record, hash string) (*platformv1.AppliedConfig, error) {
	removeErr := removeIfExists(record)
	applied := &platformv1.AppliedConfig{Steps: deps.Apply(ctx, hostDeps, config)}
	if removeErr != nil || hostruntime.Failed(applied.Steps) {
		return applied, removeErr
	}
	if err := os.MkdirAll(filepath.Dir(record), 0o755); err != nil {
		return applied, err
	}
	return applied, writeAtomic(record, func(w io.Writer) error {
		_, err := io.WriteString(w, hash)
		return err
	})
}

func legsPresence(deps Deps, legs []platformv1.TenantLegSpec, generation int64) []metav1.Condition {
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
		return []metav1.Condition{condition(platformv1.ConditionTenantLegsPresent, metav1.ConditionFalse, "LegInterfaceMissing", strings.Join(missing, ","), generation)}
	}
	return []metav1.Condition{condition(platformv1.ConditionTenantLegsPresent, metav1.ConditionTrue, "Present", "", generation)}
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

func firstFailure(steps []platformv1.StepResult) string {
	for _, s := range steps {
		if s.State == hostruntime.StateFailed {
			return s.Name + ": " + s.Message
		}
	}
	return ""
}

func condition(conditionType string, status metav1.ConditionStatus, reason, message string, generation int64) metav1.Condition {
	return metav1.Condition{Type: conditionType, Status: status, Reason: reason, Message: message, ObservedGeneration: generation, LastTransitionTime: metav1.Now()}
}
