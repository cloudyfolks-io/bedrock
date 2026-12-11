package operator

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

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

// RebootGateReconciler checks, for every host that kured is about to
// reboot, that Ceph is HEALTH_OK now (ceph status, not a Prometheus
// scrape) and that no other host is down, cordoned or fenced. It writes the
// result to status.rebootGate; kured's reboot command, bedrock reboot-gate,
// waits for a check made after the drain. The Prometheus alert
// BedrockRebootBlockedByCeph lags Ceph by a scrape and a rule evaluation:
// on the 3-node lab a host rebooted in that gap.
type RebootGateReconciler struct {
	Client client.Client
	Exec   execFunc
	Now    func() time.Time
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
	if !pending {
		if host.Status.RebootGate == nil {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, r.patch(ctx, &host, nil)
	}
	now := r.now()
	if gate := host.Status.RebootGate; gate != nil {
		if wait := gate.CheckedAt.Add(rebootGateInterval).Sub(now); wait > time.Second {
			return ctrl.Result{RequeueAfter: wait}, nil
		}
	}
	problems, err := r.problems(ctx, host.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	gate := &v1alpha1.RebootGateStatus{Allowed: len(problems) == 0, CheckedAt: metav1.NewTime(now), Message: strings.Join(problems, "; ")}
	return ctrl.Result{RequeueAfter: rebootGateInterval}, r.patch(ctx, &host, gate)
}

// problems lists why the host must not reboot now.
func (r *RebootGateReconciler) problems(ctx context.Context, name string) ([]string, error) {
	var nodes corev1.NodeList
	if err := r.Client.List(ctx, &nodes); err != nil {
		return nil, err
	}
	var hosts v1alpha1.HostList
	if err := r.Client.List(ctx, &hosts); err != nil {
		return nil, err
	}
	problems := otherHostRebootProblems(name, nodes.Items, hosts.Items)
	report, err := readCeph(ctx, r.Client, r.Exec)
	if err != nil {
		problems = append(problems, "ceph: cannot read the status: "+err.Error())
	} else if problem := cephHealthProblem(report); problem != "" {
		problems = append(problems, problem)
	}
	return problems, nil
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

func (r *RebootGateReconciler) patch(ctx context.Context, host *v1alpha1.Host, gate *v1alpha1.RebootGateStatus) error {
	patched := host.DeepCopy()
	patched.Status.RebootGate = gate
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
