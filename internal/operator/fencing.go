package operator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/bmc"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

const (
	bmcCheckInterval     = time.Hour
	bmcRetryInterval     = 5 * time.Minute
	powerOffTimeout      = 2 * time.Minute
	powerOffReadGap      = 2 * time.Second
	fencePollInterval    = 5 * time.Second
	fenceSlowInterval    = 5 * time.Minute
	fenceStepRetry       = 30 * time.Second
	maxFenceBackoff      = 5 * time.Minute
	fenceEventComponent  = "bedrock-fencing"
	confirmedByBMC       = "bmc"
	reasonFenceCancelled = "Cancelled"
	reasonNotFenced      = "NotFenced"
	reasonFenceRecovered = "Recovered"
	reasonSameBoot       = "SameBoot"
	reasonPowerOffFailed = "PowerOffFailed"
	reasonBMCMismatch    = "BMCMismatch"
)

// FencingReconciler fences dead hosts: it confirms that a host is off,
// through its BMC or an admin, blocklists the host's Ceph clients and sets
// the out-of-service taint, so Kubernetes and KubeVirt start the host's
// workloads elsewhere. It releases the host when it is back after a
// restart. See docs/runbooks/fence-host.md.
type FencingReconciler struct {
	Client    client.Client
	APIReader client.Reader
	Exec      execFunc
	Recorder  record.EventRecorder
	// BMC builds the BMC client of a host; nil reads the Secret of
	// spec.bmc.secretRef.
	BMC   func(ctx context.Context, host v1alpha1.Host) (bmc.Client, error)
	Now   func() time.Time
	Sleep func(time.Duration)

	// secretChanged holds the hosts whose BMC Secret changed since their
	// last BMC check; the next reconcile checks the BMC again at once.
	secretMu      sync.Mutex
	secretChanged map[string]bool
}

// bmcSecretChanged marks the hosts that reference the Secret, so their BMC
// is checked again with the new credentials.
func (r *FencingReconciler) bmcSecretChanged(hosts []string) {
	r.secretMu.Lock()
	defer r.secretMu.Unlock()
	if r.secretChanged == nil {
		r.secretChanged = map[string]bool{}
	}
	for _, host := range hosts {
		r.secretChanged[host] = true
	}
}

func (r *FencingReconciler) takeSecretChanged(host string) bool {
	r.secretMu.Lock()
	defer r.secretMu.Unlock()
	changed := r.secretChanged[host]
	delete(r.secretChanged, host)
	return changed
}

// hostsWithBMCSecret lists the Hosts whose spec.bmc.secretRef names the
// Secret.
func hostsWithBMCSecret(hosts []v1alpha1.Host, namespace, name string) []string {
	if namespace != release.SystemNamespace {
		return nil
	}
	var out []string
	for _, host := range hosts {
		if host.Spec.BMC != nil && host.Spec.BMC.SecretRef == name {
			out = append(out, host.Name)
		}
	}
	return out
}

func (r *FencingReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *FencingReconciler) sleep(d time.Duration) {
	if r.Sleep != nil {
		r.Sleep(d)
		return
	}
	time.Sleep(d)
}

func (r *FencingReconciler) event(host *v1alpha1.Host, kind, reason, message string) {
	if r.Recorder != nil {
		r.Recorder.Event(host, kind, reason, message)
	}
}

func (r *FencingReconciler) ceph(target string) fenceCeph {
	return fenceCeph{client: r.Client, exec: r.Exec, target: target}
}

func (r *FencingReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	in, err := r.input(ctx, req.Name)
	if err != nil || in == nil {
		return ctrl.Result{}, err
	}
	if removing(in.Host) {
		return ctrl.Result{}, nil
	}
	checkAgain, err := r.checkBMC(ctx, in)
	if err != nil {
		return ctrl.Result{}, err
	}
	result, err := r.step(ctx, in)
	if checkAgain > 0 && (result.RequeueAfter == 0 || checkAgain < result.RequeueAfter) {
		result.RequeueAfter = checkAgain
	}
	return result, err
}

func (r *FencingReconciler) input(ctx context.Context, name string) (*fenceInput, error) {
	var host v1alpha1.Host
	if err := r.Client.Get(ctx, client.ObjectKey{Name: name}, &host); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	var hosts v1alpha1.HostList
	if err := r.Client.List(ctx, &hosts); err != nil {
		return nil, err
	}
	var nodes corev1.NodeList
	if err := r.Client.List(ctx, &nodes); err != nil {
		return nil, err
	}
	values, err := settings.Effective(ctx, r.Client)
	if err != nil {
		return nil, err
	}
	in := &fenceInput{Now: r.now(), Host: host, Hosts: hosts.Items, Nodes: nodes.Items, Settings: parseFenceSettings(values)}
	if node, ok := findNode(nodes.Items, name); ok {
		in.Node = &node
	}
	if in.Lease, err = r.lease(ctx, name); err != nil {
		return nil, err
	}
	var upgrades v1alpha1.NodeUpgradeList
	if err := r.Client.List(ctx, &upgrades); err != nil {
		return nil, err
	}
	for _, upgrade := range upgrades.Items {
		if upgrade.Spec.Node == name && slices.ContainsFunc(upgrade.Status.Steps, func(step v1alpha1.NodeUpgradeStepStatus) bool { return step.State == v1alpha1.StepRunning }) {
			in.Upgrading = true
		}
	}
	return in, nil
}

// lease reads the Node lease live from the API server. A read that needs
// etcd quorum is the proof that this operator is on the majority side.
func (r *FencingReconciler) lease(ctx context.Context, name string) (*coordinationv1.Lease, error) {
	var lease coordinationv1.Lease
	err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: nodeLeaseNamespace, Name: name}, &lease)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &lease, nil
}

// live refreshes the Node and the lease from the API server, right before
// an action that cannot be undone.
func (r *FencingReconciler) live(ctx context.Context, in *fenceInput) error {
	var node corev1.Node
	err := r.APIReader.Get(ctx, client.ObjectKey{Name: in.Host.Name}, &node)
	switch {
	case apierrors.IsNotFound(err):
		in.Node = nil
	case err != nil:
		return err
	default:
		in.Node = &node
	}
	lease, err := r.lease(ctx, in.Host.Name)
	if err != nil {
		return err
	}
	in.Lease = lease
	in.Now = r.now()
	return nil
}

func (r *FencingReconciler) step(ctx context.Context, in *fenceInput) (ctrl.Result, error) {
	switch fencePhase(in.Host) {
	case v1alpha1.FencePhasePoweringOff:
		return r.poweringOff(ctx, in)
	case v1alpha1.FencePhaseIsolating:
		return r.isolate(ctx, in)
	case v1alpha1.FencePhaseFenced:
		return r.fenced(ctx, in)
	case v1alpha1.FencePhaseRecovering:
		return r.recover(ctx, in)
	default:
		return r.watch(ctx, in)
	}
}

// watch handles a host that is not fenced: healthy, suspected, waiting for
// an admin, or after a failed BMC fence.
func (r *FencingReconciler) watch(ctx context.Context, in *fenceInput) (ctrl.Result, error) {
	phase := fencePhase(in.Host)
	ready, _ := nodeReadySince(in.Node)
	if in.Node == nil || ready {
		if phase == "" {
			return ctrl.Result{}, r.dropStaleRequests(ctx, in)
		}
		if in.Node == nil {
			return ctrl.Result{}, r.cancel(ctx, in, "the host has no Node")
		}
		return ctrl.Result{}, r.cancel(ctx, in, "the Node is Ready again")
	}
	if at, by, problem := adminConfirmation(*in); !at.IsZero() {
		return r.confirm(ctx, in, "admin "+by, at)
	} else if problem != "" {
		r.event(&in.Host, corev1.EventTypeWarning, "FenceConfirmationIgnored", problem+"; the annotation is removed")
		if err := r.removeAnnotations(ctx, in, v1alpha1.AnnotationFenceConfirmedOff, v1alpha1.AnnotationFenceConfirmedBy); err != nil {
			return ctrl.Result{}, err
		}
	}
	if phase == "" {
		if silent, wait := kubeletSilent(*in); !silent {
			// Not suspected: no fencing status and no Fenced condition.
			return ctrl.Result{RequeueAfter: max(wait, fencePollInterval)}, nil
		}
		now := metav1.NewTime(in.Now)
		message := "the Node is not Ready; waiting for the grace period"
		r.event(&in.Host, corev1.EventTypeNormal, "FenceSuspected", message)
		return ctrl.Result{RequeueAfter: fencePollInterval}, r.setFencing(ctx, in, &v1alpha1.HostFencingStatus{Phase: v1alpha1.FencePhaseSuspected, SuspectedAt: &now, Message: message})
	}
	if phase == v1alpha1.FencePhaseFailed {
		return ctrl.Result{RequeueAfter: fenceSlowInterval}, nil
	}
	if problems := basicProblems(*in); len(problems) > 0 {
		return r.await(ctx, in, problems)
	}
	if requested, problem := fenceRequested(*in); requested {
		if refused := bmcRefused(in.Host); refused != "" {
			return r.await(ctx, in, []string{refused})
		}
		if stale, wait := staleFor(in.Now, leaseRenewedAt(in.Lease), requestedLeaseAge); !stale {
			return ctrl.Result{RequeueAfter: wait}, nil
		}
		return r.powerOff(ctx, in, true)
	} else if problem != "" {
		r.event(&in.Host, corev1.EventTypeWarning, "FenceRequestIgnored", problem+"; the annotation is removed")
		if err := r.removeAnnotations(ctx, in, v1alpha1.AnnotationFenceRequested); err != nil {
			return ctrl.Result{}, err
		}
	}
	dead, why, wait := deadFor(*in, in.Settings.Grace)
	if !dead {
		if phase == v1alpha1.FencePhaseSuspected && in.Host.Status.Fencing.Message != why {
			fencing := in.Host.Status.Fencing.DeepCopy()
			fencing.Message = why
			if err := r.setFencing(ctx, in, fencing); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	if holds := plannedHolds(*in); len(holds) > 0 {
		message := "automatic fencing holds for a planned outage (" + strings.Join(holds, "; ") + "); bedrock node fence " + in.Host.Name + " still works"
		if phase != v1alpha1.FencePhaseSuspected || in.Host.Status.Fencing.Message != message {
			fencing := in.Host.Status.Fencing.DeepCopy()
			fencing.Phase, fencing.Message = v1alpha1.FencePhaseSuspected, message
			if err := r.setFencing(ctx, in, fencing); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{RequeueAfter: time.Minute}, nil
	}
	if problems := automaticProblems(*in); len(problems) > 0 {
		return r.await(ctx, in, problems)
	}
	return r.powerOff(ctx, in, false)
}

// await records that the host needs an admin.
func (r *FencingReconciler) await(ctx context.Context, in *fenceInput, problems []string) (ctrl.Result, error) {
	message := "waiting for bedrock node fence " + in.Host.Name + " --confirm-powered-off: " + strings.Join(problems, "; ")
	current := in.Host.Status.Fencing
	if current != nil && current.Phase == v1alpha1.FencePhaseAwaitingConfirmation && current.Message == message {
		return ctrl.Result{RequeueAfter: fencePollInterval * 6}, nil
	}
	fencing := &v1alpha1.HostFencingStatus{Phase: v1alpha1.FencePhaseAwaitingConfirmation, Message: message}
	if current != nil {
		fencing = current.DeepCopy()
		fencing.Phase, fencing.Message = v1alpha1.FencePhaseAwaitingConfirmation, message
	}
	if current == nil || current.Phase != v1alpha1.FencePhaseAwaitingConfirmation {
		r.event(&in.Host, corev1.EventTypeWarning, "FenceAwaitingConfirmation", message)
	}
	return ctrl.Result{RequeueAfter: fencePollInterval * 6}, r.setFencing(ctx, in, fencing)
}

// storage reads the Ceph view of the host, or nil without Ceph.
func (r *FencingReconciler) storage(ctx context.Context, in *fenceInput) (*storageLiveness, error) {
	present, err := cephPresent(ctx, r.Client)
	if err != nil || !present {
		return nil, err
	}
	return r.ceph(in.Host.Name).liveness(ctx, in.Host, in.Node)
}

// powerOff checks the quorum gates on fresh data and asks the BMC to cut
// the power.
func (r *FencingReconciler) powerOff(ctx context.Context, in *fenceInput, requested bool) (ctrl.Result, error) {
	if err := r.live(ctx, in); err != nil {
		return ctrl.Result{}, err
	}
	if problems := basicProblems(*in); len(problems) > 0 {
		return r.await(ctx, in, problems)
	}
	if !requested {
		if dead, _, wait := deadFor(*in, in.Settings.Grace); !dead {
			return ctrl.Result{RequeueAfter: max(wait, time.Second)}, nil
		}
		if problems := automaticProblems(*in); len(problems) > 0 {
			return r.await(ctx, in, problems)
		}
	} else if stale, wait := staleFor(in.Now, leaseRenewedAt(in.Lease), requestedLeaseAge); !stale {
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	storage, err := r.storage(ctx, in)
	if err != nil {
		return r.await(ctx, in, []string{"ceph: cannot read the monitor quorum and the OSDs: " + err.Error()})
	}
	problems := quorumProblems(*in, storage)
	if !requested {
		problems = append(problems, storageAliveProblems(storage)...)
	}
	if len(problems) > 0 {
		return r.await(ctx, in, problems)
	}
	fencing := &v1alpha1.HostFencingStatus{Phase: v1alpha1.FencePhasePoweringOff}
	if current := in.Host.Status.Fencing; current != nil {
		fencing = current.DeepCopy()
		fencing.Phase = v1alpha1.FencePhasePoweringOff
	}
	if in.Lease != nil && fencing.LeaseVersion == "" {
		fencing.LeaseVersion = in.Lease.ResourceVersion
	}
	fencing.NextAttemptAt = nil
	fencing.Message = "asking the BMC to power the host off"
	if err := r.setFencing(ctx, in, fencing); err != nil {
		return ctrl.Result{}, err
	}
	return r.sendForceOff(ctx, in)
}

func (r *FencingReconciler) bmcClient(ctx context.Context, host v1alpha1.Host) (bmc.Client, error) {
	if r.BMC != nil {
		return r.BMC(ctx, host)
	}
	return redfishFromSecret(ctx, r.APIReader, host)
}

func redfishFromSecret(ctx context.Context, reader client.Reader, host v1alpha1.Host) (bmc.Client, error) {
	spec := host.Spec.BMC
	if spec == nil {
		return nil, errors.New("the host has no spec.bmc")
	}
	var secret corev1.Secret
	if err := reader.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: spec.SecretRef}, &secret); err != nil {
		return nil, fmt.Errorf("bmc secret %s/%s: %w", release.SystemNamespace, spec.SecretRef, err)
	}
	return bmc.NewRedfish(bmc.Config{
		Address: spec.Address, SystemID: spec.SystemID, InsecureSkipVerify: spec.InsecureSkipVerify,
		Username: credential(secret.Data["username"]), Password: credential(secret.Data["password"]), CA: secret.Data["ca.crt"],
	})
}

// credential drops one trailing newline (\n or \r\n) from a Secret value:
// `echo password | base64` and `kubectl create secret --from-file` of a
// file written by an editor add one, and the BMC then answers 401. Other
// whitespace is kept, as it may be part of the password.
func credential(value []byte) string {
	text := string(value)
	if trimmed, ok := strings.CutSuffix(text, "\n"); ok {
		return strings.TrimSuffix(trimmed, "\r")
	}
	return text
}

func (r *FencingReconciler) sendForceOff(ctx context.Context, in *fenceInput) (ctrl.Result, error) {
	client, err := r.bmcClient(ctx, in.Host)
	if err == nil {
		err = client.ForceOff(ctx)
	}
	if err != nil {
		return r.bmcFailure(ctx, in, "power-off: "+err.Error())
	}
	fencing := in.Host.Status.Fencing.DeepCopy()
	now := metav1.NewTime(r.now())
	fencing.PowerOffAt = &now
	fencing.NextAttemptAt = nil
	fencing.Message = "the BMC accepted ForceOff; waiting for the power state Off"
	r.event(&in.Host, corev1.EventTypeNormal, "FencePowerOff", "asked the BMC to power off the host")
	return ctrl.Result{RequeueAfter: fencePollInterval}, r.setFencing(ctx, in, fencing)
}

func fenceBackoff(failures int32) time.Duration {
	backoff := fenceStepRetry
	for i := int32(1); i < failures && backoff < maxFenceBackoff; i++ {
		backoff *= 2
	}
	return min(backoff, maxFenceBackoff)
}

func (r *FencingReconciler) bmcFailure(ctx context.Context, in *fenceInput, message string) (ctrl.Result, error) {
	fencing := in.Host.Status.Fencing.DeepCopy()
	fencing.Failures++
	backoff := fenceBackoff(fencing.Failures)
	next := metav1.NewTime(r.now().Add(backoff))
	fencing.NextAttemptAt = &next
	fencing.Message = fmt.Sprintf("BMC attempt %d failed: %s. Next attempt at %s. You can confirm the power-off by hand: bedrock node fence %s --confirm-powered-off", fencing.Failures, message, next.UTC().Format(time.RFC3339), in.Host.Name)
	r.event(&in.Host, corev1.EventTypeWarning, "FencePowerOffFailed", message)
	return ctrl.Result{RequeueAfter: backoff}, r.setFencing(ctx, in, fencing)
}

// poweringOff waits for the power state Off. Two reads 2 s apart must say
// Off. A lease renewal after the power-off means the BMC switched off
// another machine.
func (r *FencingReconciler) poweringOff(ctx context.Context, in *fenceInput) (ctrl.Result, error) {
	fencing := in.Host.Status.Fencing
	if at, by, _ := adminConfirmation(*in); !at.IsZero() {
		return r.confirm(ctx, in, "admin "+by, at)
	}
	if in.Lease != nil && fencing.LeaseVersion != "" && in.Lease.ResourceVersion != fencing.LeaseVersion {
		if fencing.PowerOffAt == nil {
			return ctrl.Result{}, r.cancel(ctx, in, "the host renewed its lease before the BMC accepted a power-off")
		}
		return ctrl.Result{}, r.mismatch(ctx, in, "the Node lease was renewed after the BMC reported the power-off, so the BMC controls another machine or lies about the power state")
	}
	if fencing.NextAttemptAt != nil {
		if wait := fencing.NextAttemptAt.Sub(in.Now); wait > 0 {
			return ctrl.Result{RequeueAfter: wait}, nil
		}
		return r.powerOff(ctx, in, fenceRequestedNow(*in))
	}
	if fencing.PowerOffAt == nil {
		return r.powerOff(ctx, in, fenceRequestedNow(*in))
	}
	client, err := r.bmcClient(ctx, in.Host)
	if err != nil {
		return r.bmcFailure(ctx, in, err.Error())
	}
	off, state, err := r.offTwice(ctx, client)
	if err != nil {
		return r.bmcFailure(ctx, in, "power state: "+err.Error())
	}
	if !off {
		if in.Now.Sub(fencing.PowerOffAt.Time) > powerOffTimeout {
			return r.bmcFailure(ctx, in, fmt.Sprintf("the power state is still %s %s after ForceOff", state, powerOffTimeout))
		}
		return ctrl.Result{RequeueAfter: fencePollInterval}, nil
	}
	if err := r.live(ctx, in); err != nil {
		return ctrl.Result{}, err
	}
	if in.Lease != nil && fencing.LeaseVersion != "" && in.Lease.ResourceVersion != fencing.LeaseVersion {
		return ctrl.Result{}, r.mismatch(ctx, in, "the Node lease was renewed after the power-off, so the BMC controls another machine")
	}
	return r.confirm(ctx, in, confirmedByBMC, r.now())
}

func fenceRequestedNow(in fenceInput) bool {
	requested, _ := fenceRequested(in)
	return requested
}

func (r *FencingReconciler) offTwice(ctx context.Context, c bmc.Client) (bool, string, error) {
	system, err := c.System(ctx, false)
	if err != nil {
		return false, "", err
	}
	if system.PowerState != bmc.PowerOff {
		return false, system.PowerState, nil
	}
	r.sleep(powerOffReadGap)
	system, err = c.System(ctx, false)
	if err != nil {
		return false, "", err
	}
	return system.PowerState == bmc.PowerOff, system.PowerState, nil
}

// mismatch stops every automatic action for the host: the BMC did not
// stop it. BMCVerified stays False until spec.bmc changes.
func (r *FencingReconciler) mismatch(ctx context.Context, in *fenceInput, message string) error {
	fencing := in.Host.Status.Fencing.DeepCopy()
	fencing.Phase = v1alpha1.FencePhaseFailed
	fencing.Failures++
	fencing.Message = message + ". Automatic fencing of this host is off until spec.bmc changes; check the BMC address"
	r.event(&in.Host, corev1.EventTypeWarning, "FenceBMCMismatch", message)
	patched := in.Host.DeepCopy()
	patched.Status.Fencing = fencing
	v1alpha1.SetCondition(&patched.Status.Conditions, fencedCondition(*patched))
	v1alpha1.SetCondition(&patched.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionBMCVerified, Status: metav1.ConditionFalse, Reason: reasonPowerOffMismatch, Message: message, ObservedGeneration: in.Host.Generation})
	return r.patchStatus(ctx, in, patched)
}

// confirm records the confirmed isolation and plans the blocklist. The
// isolation steps follow in the next reconcile.
func (r *FencingReconciler) confirm(ctx context.Context, in *fenceInput, by string, at time.Time) (ctrl.Result, error) {
	if err := r.live(ctx, in); err != nil {
		return ctrl.Result{}, err
	}
	if problems := basicProblems(*in); len(problems) > 0 {
		r.event(&in.Host, corev1.EventTypeWarning, "FenceConfirmationIgnored", strings.Join(problems, "; "))
		if in.Node != nil && nodeReady(*in.Node) {
			return ctrl.Result{}, r.cancel(ctx, in, "the Node is Ready again")
		}
		return r.await(ctx, in, problems)
	}
	var blocklist []string
	present, err := cephPresent(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	if present {
		exclude, err := r.sharedAddresses(ctx)
		if err != nil {
			return ctrl.Result{}, err
		}
		blocklist = blocklistAddresses(*in, exclude)
		if len(blocklist) == 0 {
			return r.await(ctx, in, []string{"no address of the host to blocklist in Ceph"})
		}
	}
	fencing := &v1alpha1.HostFencingStatus{}
	if current := in.Host.Status.Fencing; current != nil {
		fencing = current.DeepCopy()
	}
	confirmed := metav1.NewTime(at)
	fencing.Phase = v1alpha1.FencePhaseIsolating
	fencing.ConfirmedAt = &confirmed
	fencing.ConfirmedBy = by
	fencing.BootID = in.Node.Status.NodeInfo.BootID
	fencing.Blocklist = blocklist
	fencing.Failures = 0
	fencing.NextAttemptAt = nil
	fencing.Message = fmt.Sprintf("power-off confirmed by %s; isolating the host", by)
	r.event(&in.Host, corev1.EventTypeNormal, "FenceConfirmed", fencing.Message)
	return ctrl.Result{RequeueAfter: time.Second}, r.setFencing(ctx, in, fencing)
}

// sharedAddresses are addresses that move between hosts: the API VIP and
// the LoadBalancer ingress IPs. They are never blocklisted.
func (r *FencingReconciler) sharedAddresses(ctx context.Context) ([]string, error) {
	var out []string
	var clusters v1alpha1.ClusterList
	if err := r.Client.List(ctx, &clusters); err != nil {
		return nil, err
	}
	for _, cluster := range clusters.Items {
		out = append(out, cluster.Spec.API.VIP)
	}
	var services corev1.ServiceList
	if err := r.APIReader.List(ctx, &services); err != nil {
		return nil, err
	}
	for _, service := range services.Items {
		for _, ingress := range service.Status.LoadBalancer.Ingress {
			out = append(out, ingress.IP)
		}
		out = append(out, service.Spec.ExternalIPs...)
	}
	return out, nil
}

// isolate blocklists the Ceph clients of the host, sets the out-of-service
// taint, force-deletes the pods of the Node and deletes its
// VolumeAttachments. Every step checks the live state first.
func (r *FencingReconciler) isolate(ctx context.Context, in *fenceInput) (ctrl.Result, error) {
	fencing := in.Host.Status.Fencing.DeepCopy()
	if len(fencing.Blocklist) > 0 {
		if err := r.ceph(in.Host.Name).blocklist(ctx, fencing.Blocklist); err != nil {
			return r.isolationFailure(ctx, in, "ceph blocklist: "+err.Error())
		}
	}
	if in.Node != nil {
		if !fencing.Tainted {
			fencing.Tainted = true
			if err := r.setFencing(ctx, in, fencing); err != nil {
				return ctrl.Result{}, err
			}
			fencing = in.Host.Status.Fencing.DeepCopy()
		}
		if err := r.taint(ctx, in.Host.Name, true); err != nil {
			return ctrl.Result{}, err
		}
	}
	var poweredOff time.Time
	if fencing.ConfirmedAt != nil {
		poweredOff = fencing.ConfirmedAt.Time
	}
	left, err := r.forceDeletePods(ctx, in.Host.Name, poweredOff)
	if err != nil {
		return ctrl.Result{}, err
	}
	attachments, err := r.deleteAttachments(ctx, in.Host.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	if left > 0 {
		fencing.Message = fmt.Sprintf("waiting for %d pods of the Node to go", left)
		return ctrl.Result{RequeueAfter: fencePollInterval}, r.setFencing(ctx, in, fencing)
	}
	vmis, err := r.vmisOn(ctx, in.Host.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	fencing.Phase = v1alpha1.FencePhaseFenced
	fencing.Failures = 0
	fencing.NextAttemptAt = nil
	parts := []string{fmt.Sprintf("fenced: power-off confirmed by %s at %s", fencing.ConfirmedBy, fencing.ConfirmedAt.UTC().Format(time.RFC3339))}
	if len(fencing.Blocklist) > 0 {
		parts = append(parts, "Ceph blocklist "+strings.Join(fencing.Blocklist, " "))
	}
	parts = append(parts, "out-of-service taint set", "pods deleted")
	if attachments > 0 {
		parts = append(parts, fmt.Sprintf("%d VolumeAttachments deleted", attachments))
	}
	if len(vmis) > 0 {
		parts = append(parts, "KubeVirt restarts the VMIs "+strings.Join(vmis, ", ")+" elsewhere (runStrategy Always or RerunOnFailure)")
	}
	fencing.Message = strings.Join(parts, "; ")
	r.event(&in.Host, corev1.EventTypeNormal, "Fenced", fencing.Message)
	return ctrl.Result{RequeueAfter: fenceStepRetry}, r.setFencing(ctx, in, fencing)
}

func (r *FencingReconciler) isolationFailure(ctx context.Context, in *fenceInput, message string) (ctrl.Result, error) {
	fencing := in.Host.Status.Fencing.DeepCopy()
	fencing.Failures++
	fencing.Message = fmt.Sprintf("isolation step failed (attempt %d), the taint waits for it: %s", fencing.Failures, message)
	r.event(&in.Host, corev1.EventTypeWarning, "FenceIsolationFailed", message)
	return ctrl.Result{RequeueAfter: fenceStepRetry}, r.setFencing(ctx, in, fencing)
}

func outOfServiceTaint() corev1.Taint {
	return corev1.Taint{Key: OutOfServiceTaintKey, Value: outOfServiceTaintValue, Effect: corev1.TaintEffectNoExecute}
}

func hasOutOfServiceTaint(node corev1.Node) bool {
	return slices.ContainsFunc(node.Spec.Taints, func(t corev1.Taint) bool {
		return t.Key == OutOfServiceTaintKey && t.Effect == corev1.TaintEffectNoExecute
	})
}

func (r *FencingReconciler) taint(ctx context.Context, name string, set bool) error {
	var node corev1.Node
	err := r.APIReader.Get(ctx, client.ObjectKey{Name: name}, &node)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if hasOutOfServiceTaint(node) == set {
		return nil
	}
	patched := node.DeepCopy()
	if set {
		taint := outOfServiceTaint()
		now := metav1.NewTime(r.now())
		taint.TimeAdded = &now
		patched.Spec.Taints = append(patched.Spec.Taints, taint)
	} else {
		patched.Spec.Taints = slices.DeleteFunc(patched.Spec.Taints, func(t corev1.Taint) bool { return t.Key == OutOfServiceTaintKey })
	}
	return r.Client.Patch(ctx, patched, client.MergeFromWithOptions(&node, client.MergeFromWithOptimisticLock{}))
}

func (r *FencingReconciler) podsOn(ctx context.Context, name string) ([]corev1.Pod, error) {
	var pods corev1.PodList
	if err := r.APIReader.List(ctx, &pods, client.MatchingFields{"spec.nodeName": name}); err != nil {
		return nil, err
	}
	return pods.Items, nil
}

// forceDeletePods deletes with grace period 0 every pod bound to the Node
// that the host may have run, and returns how many of them are left.
// Kubernetes does the same for a Node with the out-of-service taint; doing
// it here does not wait for the pod garbage collector.
//
// A pod created after the confirmed power-off never ran on the host. The
// DaemonSets, and Deployments such as ovn-central whose pods tolerate every
// taint, put such a pod on the Node again at once. It holds no volume and
// waits as Pending until the host is back, so it is kept and does not hold
// the fence. Without a power-off time every pod counts.
func (r *FencingReconciler) forceDeletePods(ctx context.Context, name string, poweredOff time.Time) (int, error) {
	ran := func(pod corev1.Pod) bool {
		return poweredOff.IsZero() || pod.CreationTimestamp.Time.Before(poweredOff)
	}
	pods, err := r.podsOn(ctx, name)
	if err != nil {
		return 0, err
	}
	for _, pod := range pods {
		if !ran(pod) {
			continue
		}
		if err := client.IgnoreNotFound(r.Client.Delete(ctx, &pod, client.GracePeriodSeconds(0))); err != nil {
			return 0, fmt.Errorf("delete pod %s/%s: %w", pod.Namespace, pod.Name, err)
		}
	}
	pods, err = r.podsOn(ctx, name)
	if err != nil {
		return 0, err
	}
	left := 0
	for _, pod := range pods {
		if ran(pod) {
			left++
		}
	}
	return left, nil
}

func (r *FencingReconciler) deleteAttachments(ctx context.Context, name string) (int, error) {
	var attachments storagev1.VolumeAttachmentList
	if err := r.APIReader.List(ctx, &attachments); err != nil {
		return 0, err
	}
	deleted := 0
	for _, attachment := range attachments.Items {
		if attachment.Spec.NodeName != name || attachment.DeletionTimestamp != nil {
			continue
		}
		if err := client.IgnoreNotFound(r.Client.Delete(ctx, &attachment)); err != nil {
			return deleted, fmt.Errorf("delete VolumeAttachment %s: %w", attachment.Name, err)
		}
		deleted++
	}
	return deleted, nil
}

func (r *FencingReconciler) vmisOn(ctx context.Context, name string) ([]string, error) {
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(vmiGVK.GroupVersion().WithKind(vmiGVK.Kind + "List"))
	err := r.APIReader.List(ctx, &list)
	if meta.IsNoMatchError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, vmi := range list.Items {
		node, _, _ := unstructured.NestedString(vmi.Object, "status", "nodeName")
		if node == name {
			out = append(out, vmi.GetNamespace()+"/"+vmi.GetName())
		}
	}
	slices.Sort(out)
	return out, nil
}

// fenced keeps the taint while the host is away and starts the release
// when it is back after a restart.
func (r *FencingReconciler) fenced(ctx context.Context, in *fenceInput) (ctrl.Result, error) {
	fencing := in.Host.Status.Fencing
	if in.Node == nil {
		return ctrl.Result{RequeueAfter: fenceSlowInterval}, nil
	}
	if !hostRunning(*in) {
		// The lease has no watch; poll it, so the release follows the
		// return of the host within half a minute.
		if fencing.Tainted && !hasOutOfServiceTaint(*in.Node) {
			r.event(&in.Host, corev1.EventTypeWarning, "FenceTaintRestored", "the out-of-service taint was removed while the host is fenced; use bedrock node unfence")
			return ctrl.Result{RequeueAfter: fenceStepRetry}, r.taint(ctx, in.Host.Name, true)
		}
		return ctrl.Result{RequeueAfter: fenceStepRetry}, nil
	}
	back, why := rebooted(*in)
	if !back && unfenceRequested(in.Host) {
		back, why = true, ""
		r.event(&in.Host, corev1.EventTypeNormal, "FenceUnfenceRequested", "an admin released the host with bedrock node unfence")
	}
	if !back {
		if why != "" && fencing.Message != why {
			next := fencing.DeepCopy()
			next.Message = why
			r.event(&in.Host, corev1.EventTypeWarning, "FenceSameBoot", why)
			return ctrl.Result{RequeueAfter: fencePollInterval * 6}, r.setFencing(ctx, in, next)
		}
		return ctrl.Result{RequeueAfter: fencePollInterval * 6}, nil
	}
	next := fencing.DeepCopy()
	next.Phase = v1alpha1.FencePhaseRecovering
	next.Message = "the host is back; lifting the Ceph blocklist and the taint"
	r.event(&in.Host, corev1.EventTypeNormal, "FenceRecovering", next.Message)
	return ctrl.Result{RequeueAfter: time.Second}, r.setFencing(ctx, in, next)
}

// recover lifts the blocklist first and the taint last, so no pod starts on
// the host while Ceph still refuses it.
func (r *FencingReconciler) recover(ctx context.Context, in *fenceInput) (ctrl.Result, error) {
	fencing := in.Host.Status.Fencing
	if len(fencing.Blocklist) > 0 {
		present, err := cephPresent(ctx, r.Client)
		if err != nil {
			return ctrl.Result{}, err
		}
		if present {
			if err := r.ceph(in.Host.Name).unblocklist(ctx, fencing.Blocklist); err != nil {
				return r.isolationFailure(ctx, in, "lift the ceph blocklist: "+err.Error())
			}
		}
	}
	if fencing.Tainted {
		if err := r.taint(ctx, in.Host.Name, false); err != nil {
			return ctrl.Result{}, err
		}
	}
	message := fmt.Sprintf("released after the fence confirmed by %s", fencing.ConfirmedBy)
	r.event(&in.Host, corev1.EventTypeNormal, "FenceRecovered", message)
	return ctrl.Result{}, r.clear(ctx, in, reasonFenceRecovered, message)
}

// cancel ends a fence that never confirmed an isolation. A suspicion that
// ends before any fence step is NotFenced, not Cancelled: nothing was
// cancelled.
func (r *FencingReconciler) cancel(ctx context.Context, in *fenceInput, why string) error {
	if phase := fencePhase(in.Host); phase == v1alpha1.FencePhaseSuspected {
		return r.clear(ctx, in, reasonNotFenced, why)
	}
	r.event(&in.Host, corev1.EventTypeNormal, "FenceCancelled", why)
	return r.clear(ctx, in, reasonFenceCancelled, why)
}

func (r *FencingReconciler) clear(ctx context.Context, in *fenceInput, reason, message string) error {
	patched := in.Host.DeepCopy()
	patched.Status.Fencing = nil
	v1alpha1.SetCondition(&patched.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionFenced, Status: metav1.ConditionFalse, Reason: reason, Message: message, ObservedGeneration: in.Host.Generation})
	if err := r.patchStatus(ctx, in, patched); err != nil {
		return err
	}
	return r.removeAnnotations(ctx, in, v1alpha1.AnnotationFenceConfirmedOff, v1alpha1.AnnotationFenceConfirmedBy, v1alpha1.AnnotationFenceRequested, v1alpha1.AnnotationUnfence)
}

// dropStaleRequests removes fence annotations from a healthy host that is
// not fenced; they belong to an outage that is over.
func (r *FencingReconciler) dropStaleRequests(ctx context.Context, in *fenceInput) error {
	return r.removeAnnotations(ctx, in, v1alpha1.AnnotationFenceRequested, v1alpha1.AnnotationUnfence)
}

func (r *FencingReconciler) removeAnnotations(ctx context.Context, in *fenceInput, keys ...string) error {
	if !slices.ContainsFunc(keys, func(key string) bool { _, ok := in.Host.Annotations[key]; return ok }) {
		return nil
	}
	patched := in.Host.DeepCopy()
	for _, key := range keys {
		delete(patched.Annotations, key)
	}
	if err := r.Client.Patch(ctx, patched, client.MergeFromWithOptions(&in.Host, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	in.Host = *patched
	return nil
}

// fencedCondition maps the fencing status to the Fenced condition.
func fencedCondition(host v1alpha1.Host) metav1.Condition {
	fencing := host.Status.Fencing
	condition := metav1.Condition{Type: v1alpha1.ConditionFenced, Status: metav1.ConditionFalse, Reason: fencing.Phase, Message: fencing.Message, ObservedGeneration: host.Generation}
	switch fencing.Phase {
	case v1alpha1.FencePhaseFenced, v1alpha1.FencePhaseRecovering:
		condition.Status = metav1.ConditionTrue
		if fencing.Phase == v1alpha1.FencePhaseFenced && strings.Contains(fencing.Message, "did not restart") {
			condition.Reason = reasonSameBoot
		}
	case v1alpha1.FencePhasePoweringOff:
		if fencing.Failures > 0 {
			condition.Reason = reasonPowerOffFailed
		}
	case v1alpha1.FencePhaseFailed:
		condition.Reason = reasonBMCMismatch
	}
	if len(condition.Message) > 32768 {
		condition.Message = condition.Message[:32768]
	}
	return condition
}

func (r *FencingReconciler) setFencing(ctx context.Context, in *fenceInput, fencing *v1alpha1.HostFencingStatus) error {
	patched := in.Host.DeepCopy()
	patched.Status.Fencing = fencing
	v1alpha1.SetCondition(&patched.Status.Conditions, fencedCondition(*patched))
	return r.patchStatus(ctx, in, patched)
}

func (r *FencingReconciler) patchStatus(ctx context.Context, in *fenceInput, patched *v1alpha1.Host) error {
	if err := r.Client.Status().Patch(ctx, patched, client.MergeFromWithOptions(&in.Host, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	in.Host = *patched
	return nil
}

// checkBMC verifies once an hour that the BMC answers and belongs to the
// host. It returns when to check again.
func (r *FencingReconciler) checkBMC(ctx context.Context, in *fenceInput) (time.Duration, error) {
	host := in.Host
	condition := meta.FindStatusCondition(host.Status.Conditions, v1alpha1.ConditionBMCVerified)
	if host.Spec.BMC == nil {
		if condition == nil {
			return 0, nil
		}
		patched := host.DeepCopy()
		meta.RemoveStatusCondition(&patched.Status.Conditions, v1alpha1.ConditionBMCVerified)
		patched.Status.BMCCheckedAt = nil
		return 0, r.patchStatus(ctx, in, patched)
	}
	if phase := fencePhase(host); phase != "" && phase != v1alpha1.FencePhaseSuspected {
		return 0, nil
	}
	interval := bmcCheckInterval
	if condition != nil && condition.Status != metav1.ConditionTrue {
		interval = bmcRetryInterval
	}
	if condition != nil && condition.ObservedGeneration == host.Generation && !r.takeSecretChanged(host.Name) {
		if condition.Reason == reasonPowerOffMismatch {
			return 0, nil
		}
		if checked := host.Status.BMCCheckedAt; checked != nil {
			if wait := checked.Add(interval).Sub(in.Now); wait > 0 {
				return wait, nil
			}
		}
	}
	verified := r.verifyBMC(ctx, *in)
	verified.ObservedGeneration = host.Generation
	patched := host.DeepCopy()
	checked := metav1.NewTime(in.Now)
	patched.Status.BMCCheckedAt = &checked
	previous := condition
	v1alpha1.SetCondition(&patched.Status.Conditions, verified)
	if previous == nil || previous.Status != verified.Status || previous.Reason != verified.Reason {
		kind := corev1.EventTypeNormal
		if verified.Status != metav1.ConditionTrue {
			kind = corev1.EventTypeWarning
		}
		r.event(&in.Host, kind, "BMC"+verified.Reason, verified.Message)
	}
	if err := r.patchStatus(ctx, in, patched); err != nil {
		return 0, err
	}
	if verified.Status != metav1.ConditionTrue {
		return bmcRetryInterval, nil
	}
	return bmcCheckInterval, nil
}

func (r *FencingReconciler) verifyBMC(ctx context.Context, in fenceInput) metav1.Condition {
	condition := metav1.Condition{Type: v1alpha1.ConditionBMCVerified, Status: metav1.ConditionFalse}
	c, err := r.bmcClient(ctx, in.Host)
	if err != nil {
		condition.Reason, condition.Message = "InvalidConfig", err.Error()
		if errors.Is(err, bmc.ErrUnsupportedProtocol) {
			condition.Reason = reasonUnsupportedProtocol
		}
		return condition
	}
	system, err := c.System(ctx, true)
	if err != nil {
		condition.Reason, condition.Message = "Unreachable", err.Error()
		return condition
	}
	var macs []string
	for _, nic := range in.Host.Status.Inventory.NICs {
		macs = append(macs, nic.MAC)
	}
	match, why := bmc.Identity(system, in.Host.Status.Inventory.Firmware.SystemUUID, macs)
	if !match {
		condition.Reason, condition.Message = reasonIdentityMismatch, why
		return condition
	}
	if ready, _ := nodeReadySince(in.Node); ready && system.PowerState == bmc.PowerOff {
		condition.Reason, condition.Message = reasonPowerOffMismatch, "the BMC reports the power state Off while the Node is Ready"
		return condition
	}
	condition.Status, condition.Reason, condition.Message = metav1.ConditionTrue, "IdentityMatched", why
	return condition
}

func (r *FencingReconciler) SetupWithManager(mgr ctrl.Manager) error {
	toHost := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: obj.GetName()}}}
	})
	allHosts := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
		var hosts v1alpha1.HostList
		if err := r.Client.List(ctx, &hosts); err != nil {
			return nil
		}
		requests := make([]reconcile.Request, 0, len(hosts.Items))
		for _, host := range hosts.Items {
			requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: host.Name}})
		}
		return requests
	})
	// The BMC Secrets: only their metadata, and only in bedrock-system
	// (see managerOptions); a change checks the BMC of each Host that
	// references the Secret again.
	bmcSecrets := handler.Funcs{
		// The informer reports every Secret as created when it starts: a
		// verified BMC is not checked again for that.
		CreateFunc: func(ctx context.Context, e event.TypedCreateEvent[client.Object], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			r.enqueueBMCSecret(ctx, e.Object, q, true)
		},
		UpdateFunc: func(ctx context.Context, e event.TypedUpdateEvent[client.Object], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			if e.ObjectOld.GetResourceVersion() != e.ObjectNew.GetResourceVersion() {
				r.enqueueBMCSecret(ctx, e.ObjectNew, q, false)
			}
		},
		DeleteFunc: func(ctx context.Context, e event.TypedDeleteEvent[client.Object], q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			r.enqueueBMCSecret(ctx, e.Object, q, false)
		},
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("fencing").
		For(&v1alpha1.Host{}).
		Watches(&corev1.Node{}, toHost).
		Watches(&v1alpha1.Setting{}, allHosts).
		WatchesMetadata(&corev1.Secret{}, bmcSecrets).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(r)
}

func (r *FencingReconciler) enqueueBMCSecret(ctx context.Context, secret client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request], onlyUnverified bool) {
	var hosts v1alpha1.HostList
	if err := r.Client.List(ctx, &hosts); err != nil {
		return
	}
	candidates := hosts.Items
	if onlyUnverified {
		candidates = slices.DeleteFunc(slices.Clone(candidates), func(host v1alpha1.Host) bool {
			return v1alpha1.IsConditionTrue(host.Status.Conditions, v1alpha1.ConditionBMCVerified)
		})
	}
	names := hostsWithBMCSecret(candidates, secret.GetNamespace(), secret.GetName())
	r.bmcSecretChanged(names)
	for _, name := range names {
		q.Add(reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
	}
}
