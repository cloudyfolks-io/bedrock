package operator

import (
	"context"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// AnnotationSpreadEvicted on a Deployment records the time of the last pod
// that the spread reconciler evicted from it.
const AnnotationSpreadEvicted = "bedrock.cloudyfolks.io/spread-evicted-at"

const (
	DefaultSpreadInterval = 5 * time.Minute
	DefaultSpreadCooldown = time.Hour
)

// SpreadTargets are the Deployments of Bedrock with more than one replica
// that serve the whole cluster. Their pod anti-affinity is a preference that
// the scheduler weighs only when it places a pod: the replicas that bedrock
// init starts, and the second CoreDNS replica that comes with the first join
// while the new node is not ready yet, all land on the first node and stay
// there; so do the CDI Deployments that the CDI operator scales when the
// third controller joins, and the KubeVirt and AAQ Deployments that start
// with two replicas at init. The bedrock-operator is not listed: it would
// evict itself.
func SpreadTargets() []types.NamespacedName {
	targets := []types.NamespacedName{
		{Namespace: dnsNamespace, Name: dnsName},
		{Namespace: release.SystemNamespace, Name: authnName},
		{Namespace: release.SystemNamespace, Name: ProxyName},
		{Namespace: "kube-system", Name: "snapshot-controller"},
		{Namespace: "kubevirt", Name: "virt-operator"},
		// The CDI operator scales these to 2 when the third controller
		// joins (CDI spec.infra), while the new hosts often still carry
		// the images-importing taint, so both replicas land on one host.
		{Namespace: "cdi", Name: "cdi-apiserver"},
		{Namespace: "cdi", Name: "cdi-deployment"},
		{Namespace: "cdi", Name: "cdi-uploadproxy"},
		// KubeVirt starts two replicas of these, and AAQ two of its
		// controller and its webhook server, right at bedrock init, when
		// the first host is the only one: all of them stayed there after
		// the joins (round 4), so a failure of that host stopped the VM
		// controllers, the export proxy and the quota webhook.
		{Namespace: "kubevirt", Name: "virt-controller"},
		{Namespace: "kubevirt", Name: "virt-exportproxy"},
		{Namespace: "aaq", Name: "aaq-controller"},
		{Namespace: "aaq", Name: "aaq-server"},
		// The CSI controller plugins: 2 replicas from bedrock init, on the
		// only host. Both on one host, a drain of it stops every attach.
		{Namespace: "rook-ceph", Name: "rook-ceph.rbd.csi.ceph.com-ctrlplugin"},
		{Namespace: "rook-ceph", Name: "rook-ceph.cephfs.csi.ceph.com-ctrlplugin"},
	}
	for _, component := range release.ControlComponents {
		if component.Kind == release.KindDeployment && component.Name != "bedrock-operator" {
			targets = append(targets, types.NamespacedName{Namespace: component.Namespace, Name: component.Name})
		}
	}
	return targets
}

// SpreadReconciler evicts one pod of a SpreadTargets Deployment whose ready
// replicas all run on one node while another ready node could take one. The
// ReplicaSet makes a new pod and its anti-affinity places it on another node.
// The eviction respects the PodDisruptionBudget. It waits until the rollout
// is complete and evicts at most one pod per Deployment and cooldown, so a
// pod that the scheduler puts back on the same node does not loop.
type SpreadReconciler struct {
	Client   client.Client
	Interval time.Duration
	Cooldown time.Duration
	Now      func() time.Time
}

func (r *SpreadReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if !slices.Contains(SpreadTargets(), req.NamespacedName) {
		return ctrl.Result{}, nil
	}
	err := r.spread(ctx, req.NamespacedName)
	return ctrl.Result{RequeueAfter: r.Interval}, err
}

func (r *SpreadReconciler) spread(ctx context.Context, key types.NamespacedName) error {
	var deployment appsv1.Deployment
	if err := r.Client.Get(ctx, key, &deployment); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !rolledOut(deployment) || deployment.Spec.Replicas == nil || *deployment.Spec.Replicas < 2 {
		return nil
	}
	if at, err := time.Parse(time.RFC3339, deployment.Annotations[AnnotationSpreadEvicted]); err == nil && r.Now().Sub(at) < r.Cooldown {
		return nil
	}
	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if err != nil {
		return err
	}
	var pods corev1.PodList
	if err := r.Client.List(ctx, &pods, client.InNamespace(key.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return err
	}
	node, victim := sharedNode(pods.Items)
	if victim == nil {
		return nil
	}
	var nodes corev1.NodeList
	if err := r.Client.List(ctx, &nodes); err != nil {
		return err
	}
	if !slices.ContainsFunc(nodes.Items, func(n corev1.Node) bool { return n.Name != node && canTake(n, deployment.Spec.Template.Spec) }) {
		return nil
	}
	patch := client.MergeFrom(deployment.DeepCopy())
	if deployment.Annotations == nil {
		deployment.Annotations = map[string]string{}
	}
	deployment.Annotations[AnnotationSpreadEvicted] = r.Now().UTC().Format(time.RFC3339)
	if err := r.Client.Patch(ctx, &deployment, patch); err != nil {
		return err
	}
	err = r.Client.SubResource("eviction").Create(ctx, victim, &policyv1.Eviction{ObjectMeta: metav1.ObjectMeta{Namespace: victim.Namespace, Name: victim.Name}})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func rolledOut(d appsv1.Deployment) bool {
	if d.Spec.Replicas == nil {
		return false
	}
	want := *d.Spec.Replicas
	s := d.Status
	return s.ObservedGeneration >= d.Generation && s.Replicas == want && s.UpdatedReplicas == want && s.AvailableReplicas == want
}

// sharedNode returns the node of the pods and the pod to evict when all
// running pods are on one node, and no pod otherwise.
func sharedNode(pods []corev1.Pod) (string, *corev1.Pod) {
	var node string
	var victim *corev1.Pod
	for i := range pods {
		pod := &pods[i]
		if pod.DeletionTimestamp != nil || pod.Spec.NodeName == "" || pod.Status.Phase != corev1.PodRunning {
			continue
		}
		if node != "" && pod.Spec.NodeName != node {
			return "", nil
		}
		node = pod.Spec.NodeName
		if victim == nil || pod.Name > victim.Name {
			victim = pod
		}
	}
	return node, victim
}

// canTake tells if a pod of the template can run on the node: the node is
// ready and schedulable, its labels match the node selector and the required
// node affinity, and the template tolerates its NoSchedule and NoExecute
// taints.
func canTake(node corev1.Node, template corev1.PodSpec) bool {
	if node.Spec.Unschedulable || !nodeReady(node) {
		return false
	}
	if !labels.SelectorFromSet(template.NodeSelector).Matches(labels.Set(node.Labels)) || !requiredAffinityMatches(node, template.Affinity) {
		return false
	}
	for i := range node.Spec.Taints {
		taint := &node.Spec.Taints[i]
		if taint.Effect == corev1.TaintEffectPreferNoSchedule {
			continue
		}
		if !slices.ContainsFunc(template.Tolerations, func(t corev1.Toleration) bool { return t.ToleratesTaint(klog.Background(), taint, false) }) {
			return false
		}
	}
	return true
}

func (r *SpreadReconciler) SetupWithManager(mgr ctrl.Manager) error {
	targets := SpreadTargets()
	isTarget := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return slices.Contains(targets, types.NamespacedName{Namespace: obj.GetNamespace(), Name: obj.GetName()})
	})
	allTargets := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		requests := make([]reconcile.Request, len(targets))
		for i, target := range targets {
			requests[i] = reconcile.Request{NamespacedName: target}
		}
		return requests
	})
	nodeBecameReady := predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldNode, okOld := e.ObjectOld.(*corev1.Node)
			newNode, okNew := e.ObjectNew.(*corev1.Node)
			return okOld && okNew && (nodeReady(*newNode) != nodeReady(*oldNode) || newNode.Spec.Unschedulable != oldNode.Spec.Unschedulable || len(newNode.Spec.Taints) != len(oldNode.Spec.Taints))
		},
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("spread").
		For(&appsv1.Deployment{}, builder.WithPredicates(isTarget)).
		Watches(&corev1.Node{}, allTargets, builder.WithPredicates(nodeBecameReady)).
		Complete(r)
}

// requiredAffinityMatches tells if the node passes one of the terms of the
// required node affinity. A term passes when all its expressions and fields
// do.
func requiredAffinityMatches(node corev1.Node, affinity *corev1.Affinity) bool {
	if affinity == nil || affinity.NodeAffinity == nil || affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return true
	}
	fields := labels.Set{"metadata.name": node.Name}
	return slices.ContainsFunc(affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms, func(term corev1.NodeSelectorTerm) bool {
		return requirementsMatch(term.MatchExpressions, labels.Set(node.Labels)) && requirementsMatch(term.MatchFields, fields)
	})
}

var nodeSelectorOperators = map[corev1.NodeSelectorOperator]selection.Operator{
	corev1.NodeSelectorOpIn:           selection.In,
	corev1.NodeSelectorOpNotIn:        selection.NotIn,
	corev1.NodeSelectorOpExists:       selection.Exists,
	corev1.NodeSelectorOpDoesNotExist: selection.DoesNotExist,
	corev1.NodeSelectorOpGt:           selection.GreaterThan,
	corev1.NodeSelectorOpLt:           selection.LessThan,
}

func requirementsMatch(requirements []corev1.NodeSelectorRequirement, set labels.Set) bool {
	for _, r := range requirements {
		requirement, err := labels.NewRequirement(r.Key, nodeSelectorOperators[r.Operator], r.Values)
		if err != nil || !requirement.Matches(set) {
			return false
		}
	}
	return true
}
