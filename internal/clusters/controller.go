package clusters

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const (
	applyFailureRetry = 30 * time.Second
	provisionRetry    = 10 * time.Second
	observeInterval   = time.Minute
	tokenGrace        = 15 * time.Minute
)

type Reconciler struct {
	Client    client.Client
	Secrets   client.Reader
	Reader    client.Reader
	FabricIPs client.Reader
	Scheme    *runtime.Scheme
	Now       func() time.Time
}

type outcome struct {
	Gate         *Gate
	RequeueAfter time.Duration
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var cluster computev1.KubernetesCluster
	if err := r.Client.Get(ctx, req.NamespacedName, &cluster); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !cluster.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, cluster)
	}
	if err := r.ensureFinalizer(ctx, cluster); err != nil {
		return ctrl.Result{}, fmt.Errorf("add the finalizer: %w", err)
	}
	var ns corev1.Namespace
	if err := r.Client.Get(ctx, client.ObjectKey{Name: cluster.Namespace}, &ns); err != nil {
		return ctrl.Result{}, err
	}
	done, err := r.converge(ctx, cluster)
	if err != nil {
		return ctrl.Result{}, err
	}
	observed, err := r.observe(ctx, cluster)
	if err != nil {
		return ctrl.Result{}, err
	}
	observed.ProjectSuspended = commonv1.Suspended(&ns)
	if observed.Certificates, err = r.certificates(ctx, cluster, done.Gate, observed); err != nil {
		return ctrl.Result{}, fmt.Errorf("renew the control plane certificates: %w", err)
	}
	if err := r.writeStatus(ctx, cluster, done.Gate, observed); err != nil {
		return ctrl.Result{}, fmt.Errorf("write the cluster status: %w", err)
	}
	return ctrl.Result{RequeueAfter: requeueAfter(done, observed, cluster.Spec.Suspended || observed.ProjectSuspended)}, nil
}

func requeueAfter(done outcome, observed Observed, suspended bool) time.Duration {
	if renewal := observed.Certificates.RequeueAfter; renewal > 0 && (done.RequeueAfter == 0 || renewal < done.RequeueAfter) {
		return renewal
	}
	if done.RequeueAfter > 0 {
		return done.RequeueAfter
	}
	if DecideCluster(observed.ControlPlane, observed.Workers, suspended).Phase == computev1.KubernetesClusterPhaseProvisioning {
		return provisionRetry
	}
	return observeInterval
}

func (r *Reconciler) resolver() Resolver {
	return Resolver{Client: r.Client, Reader: r.reader(), FabricIPs: r.FabricIPs}
}

func (r *Reconciler) reader() client.Reader {
	if r.Reader != nil {
		return r.Reader
	}
	return r.Client
}

func (r *Reconciler) secretReader() client.Reader {
	if r.Secrets != nil {
		return r.Secrets
	}
	return r.Client
}

func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func OwnerLabels(name string, ns corev1.Namespace) (map[string]string, bool) {
	tenant, project := ns.Labels[commonv1.LabelTenant], ns.Labels[commonv1.LabelProject]
	if tenant == "" || project == "" {
		return nil, false
	}
	return commonv1.TenantLabels(Kind, name, tenant, project), true
}

func (r *Reconciler) converge(ctx context.Context, cluster computev1.KubernetesCluster) (outcome, error) {
	var ns corev1.Namespace
	if err := r.Client.Get(ctx, client.ObjectKey{Name: cluster.Namespace}, &ns); err != nil {
		return outcome{}, err
	}
	labels, ok := OwnerLabels(cluster.Name, ns)
	if !ok {
		return outcome{Gate: gateOf(ReasonNotInProject, "the namespace is not a project namespace")}, nil
	}
	if gate, err := r.pinReplicas(ctx, &cluster); err != nil || gate != nil {
		return outcome{Gate: gate}, err
	}
	if issues := ValidateCluster(cluster); len(issues) > 0 {
		return outcome{Gate: gateOf(ReasonInvalidSpec, "%s", IssueMessage(issues))}, nil
	}
	resolved, gate, err := r.resolver().Resolve(ctx, cluster)
	if err != nil || gate != nil {
		return outcome{Gate: gate, RequeueAfter: retryFor(gate)}, err
	}
	if HighlyAvailable(cluster.Spec) {
		return r.convergeHighlyAvailable(ctx, cluster, labels, resolved)
	}
	address := resolved.Address
	if resolved.AddressIsNew {
		address, err = r.recordAddress(ctx, cluster, resolved.Address)
		if err != nil {
			return outcome{}, fmt.Errorf("record the control plane address: %w", err)
		}
	}
	resolved.Address, resolved.NIC.Address = address, address
	return r.provision(ctx, cluster, labels, resolved)
}

// convergeHighlyAvailable records the addresses of the three pods, then
// makes the API address, records it, and only then makes the control plane:
// the certificate of the API server holds the address.
func (r *Reconciler) convergeHighlyAvailable(ctx context.Context, cluster computev1.KubernetesCluster, labels map[string]string, resolved Resolved) (outcome, error) {
	if resolved.PoolIsNew {
		pool, err := r.recordPodAddresses(ctx, cluster, resolved.PodAddresses)
		if err != nil {
			return outcome{}, fmt.Errorf("record the control plane pod addresses: %w", err)
		}
		resolved.PodAddresses = pool
		cluster.Status.ControlPlane.PodAddresses = pool
	}
	address, gate, err := r.ensureAPIAddress(ctx, cluster, labels, resolved)
	var conflict nameConflict
	if errors.As(err, &conflict) {
		return outcome{Gate: gateOf(ReasonNameConflict, "%s", conflict.Error()), RequeueAfter: applyFailureRetry}, nil
	}
	if err != nil || gate != nil {
		return outcome{Gate: gate, RequeueAfter: provisionRetry}, err
	}
	if cluster.Status.ControlPlane.Address == "" {
		if address, err = r.recordAddress(ctx, cluster, address); err != nil {
			return outcome{}, fmt.Errorf("record the control plane address: %w", err)
		}
	}
	resolved.Address = address
	return r.provision(ctx, cluster, labels, resolved)
}

func retryFor(gate *Gate) time.Duration {
	if gate == nil {
		return 0
	}
	switch gate.Reason {
	case ReasonInvalidSpec, ReasonNotInProject, ReasonVersionNotAllowed, ReasonCIDROverlap:
		return 0
	}
	return applyFailureRetry
}

func (r *Reconciler) recordAddress(ctx context.Context, cluster computev1.KubernetesCluster, address string) (string, error) {
	recorded := address
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current computev1.KubernetesCluster
		if err := r.reader().Get(ctx, client.ObjectKeyFromObject(&cluster), &current); err != nil {
			return err
		}
		if existing := current.Status.ControlPlane.Address; existing != "" {
			recorded = existing
			return nil
		}
		recorded = address
		current.Status.ControlPlane.Address = address
		return r.Client.Status().Update(ctx, &current, client.FieldOwner(computev1.KubernetesClusterFieldManager))
	})
	return recorded, err
}

type nameConflict struct{ Kind, Name string }

func (e nameConflict) Error() string {
	return fmt.Sprintf("the name of the %s %q is used by an object that this resource does not own", e.Kind, e.Name)
}

func (r *Reconciler) provision(ctx context.Context, cluster computev1.KubernetesCluster, labels map[string]string, resolved Resolved) (outcome, error) {
	done, err := r.provisionAll(ctx, cluster, labels, resolved)
	var conflict nameConflict
	if errors.As(err, &conflict) {
		return outcome{Gate: gateOf(ReasonNameConflict, "%s", conflict.Error()), RequeueAfter: applyFailureRetry}, nil
	}
	if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) {
		logf.FromContext(ctx).Error(err, "the cluster refused an object of the kubernetes cluster", "cluster", client.ObjectKeyFromObject(&cluster))
		return outcome{Gate: gateOf(ReasonApplyFailed, "the cluster refused an object of the kubernetes cluster"), RequeueAfter: applyFailureRetry}, nil
	}
	return done, err
}

func (r *Reconciler) provisionAll(ctx context.Context, cluster computev1.KubernetesCluster, labels map[string]string, resolved Resolved) (outcome, error) {
	controlPlane, err := RenderControlPlane(ControlPlaneInput{Cluster: cluster, Labels: labels, Address: resolved.Address, PodAddresses: resolved.PodAddresses, NIC: resolved.NIC, RuntimeClass: resolved.RuntimeClass})
	if err != nil {
		return outcome{}, err
	}
	if err := r.applyOwned(ctx, controlPlane, cluster); err != nil {
		return outcome{}, fmt.Errorf("apply the control plane: %w", err)
	}
	for _, budget := range RenderBudgets(cluster, labels) {
		if err := r.applyBudget(ctx, budget, cluster); err != nil {
			return outcome{}, fmt.Errorf("apply the disruption budget %s: %w", budget.Name, err)
		}
	}
	view, err := r.observeControlPlane(ctx, cluster)
	if err != nil || !view.Ready {
		return outcome{RequeueAfter: provisionRetry}, err
	}
	return r.syncWorkers(ctx, cluster, labels)
}

func (r *Reconciler) applyOwned(ctx context.Context, desired *unstructured.Unstructured, owner computev1.KubernetesCluster) error {
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(desired.GroupVersionKind())
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(desired), existing)
	if err == nil && !metav1.IsControlledBy(existing, &owner) {
		return nameConflict{Kind: desired.GetKind(), Name: desired.GetName()}
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return ssa.Apply(ctx, r.Client, desired, computev1.KubernetesClusterFieldManager)
}

func (r *Reconciler) applyBudget(ctx context.Context, desired *policyv1.PodDisruptionBudget, owner computev1.KubernetesCluster) error {
	var existing policyv1.PodDisruptionBudget
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(desired), &existing)
	if err == nil && !metav1.IsControlledBy(&existing, &owner) {
		return nameConflict{Kind: "PodDisruptionBudget", Name: desired.Name}
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return ssa.Apply(ctx, r.Client, desired, computev1.KubernetesClusterFieldManager)
}

func (r *Reconciler) writeStatus(ctx context.Context, cluster computev1.KubernetesCluster, gate *Gate, observed Observed) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current computev1.KubernetesCluster
		if err := r.reader().Get(ctx, client.ObjectKeyFromObject(&cluster), &current); err != nil {
			return client.IgnoreNotFound(err)
		}
		desired := current.DeepCopy()
		desired.Status = StatusOf(current, gate, observed, current.Status.ControlPlane.Address, r.now())
		if equality.Semantic.DeepEqual(current.Status, desired.Status) {
			return nil
		}
		return r.Client.Status().Update(ctx, desired, client.FieldOwner(computev1.KubernetesClusterFieldManager))
	})
}
