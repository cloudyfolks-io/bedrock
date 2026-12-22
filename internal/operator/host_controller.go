package operator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/roles"
)

type HostReconciler struct {
	Client    client.Client
	APIReader client.Reader
	// Release is the version of the release that the operator embeds.
	Release string
}

func (r *HostReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	result, hostErr := r.reconcileHost(ctx, req)
	now := time.Now()
	requeue, grantErr := r.reconcileAuthnRestart(ctx, now)
	if requeue > 0 && (result.RequeueAfter == 0 || requeue < result.RequeueAfter) {
		result.RequeueAfter = requeue
	}
	renewRequeue, renewErr := r.reconcileCertRenewal(ctx, now)
	if renewRequeue > 0 && (result.RequeueAfter == 0 || renewRequeue < result.RequeueAfter) {
		result.RequeueAfter = renewRequeue
	}
	tokenRequeue, tokenErr := r.reconcileWebhookToken(ctx, now)
	if tokenRequeue > 0 && (result.RequeueAfter == 0 || tokenRequeue < result.RequeueAfter) {
		result.RequeueAfter = tokenRequeue
	}
	return result, errors.Join(hostErr, grantErr, renewErr, tokenErr)
}

func (r *HostReconciler) reconcileHost(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var host v1alpha1.Host
	err := r.Client.Get(ctx, req.NamespacedName, &host)
	if apierrors.IsNotFound(err) {
		return ctrl.Result{}, r.createHostFromNode(ctx, req.Name)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	var node corev1.Node
	err = r.Client.Get(ctx, client.ObjectKey{Name: host.Name}, &node)
	if apierrors.IsNotFound(err) {
		next := hostStatus(host, nil, metav1.ConditionFalse, "NodeMissing", "no Node with this name")
		return ctrl.Result{}, r.updateStatus(ctx, host, next)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	patch := client.MergeFromWithOptions(node.DeepCopy(), client.MergeFromWithOptimisticLock{})
	changed := ApplyRoles(&node, host.Spec.Roles, host.Spec.Management.Enabled)
	changed = ApplyNetworkManager(&node, host.Status.Inventory.NetworkManager) || changed
	lift, waitImports := importsSettled(node, host, time.Now())
	if lift {
		node.Spec.Taints = slices.DeleteFunc(node.Spec.Taints, func(t corev1.Taint) bool { return t.Key == roles.ImagesImportingTaint })
		changed = true
	}
	if changed {
		if err := r.Client.Patch(ctx, &node, patch); err != nil {
			return ctrl.Result{}, err
		}
	}
	if lift {
		if err := r.restartImagePulls(ctx, node.Name); err != nil {
			return ctrl.Result{}, err
		}
	}
	cluster, err := r.cluster(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.requireClusterForExistingConfig(ctx, host, cluster); err != nil {
		return ctrl.Result{}, err
	}
	host, err = r.ensureAdoptDevices(ctx, host, cluster)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.ensureHostConfig(ctx, host, cluster); err != nil {
		return ctrl.Result{}, err
	}
	cephDevices, err := readCephDevices(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	next := hostStatus(host, &node, metav1.ConditionTrue, "RolesApplied", "")
	setStorageDevicesCondition(&next, host, cephDevices[host.Name], clusterAdoptFSID(cluster))
	return ctrl.Result{RequeueAfter: waitImports}, r.updateStatus(ctx, host, next)
}

// setStorageDevicesCondition says on the Host which of its devices the
// operator leaves out of the CephCluster, and why.
func setStorageDevicesCondition(status *v1alpha1.HostStatus, host v1alpha1.Host, live []string, adoptFSID string) {
	condition := storageDevicesCondition(host, live, adoptFSID)
	if condition == nil {
		meta.RemoveStatusCondition(&status.Conditions, v1alpha1.ConditionStorageDevicesAccepted)
		return
	}
	v1alpha1.SetCondition(&status.Conditions, *condition)
}

const (
	importsPoll = 15 * time.Second
	// importsMaxWait lifts the taint of a node whose agent never reports
	// the import, so a broken agent does not keep a host empty for ever.
	importsMaxWait = time.Hour
)

// importsSettled says when the taint bedrock.cloudyfolks.io/images-importing
// of a joined node goes: when its agent has reported since the node
// registered and does not report the reason Importing any more. Else it
// says when to look again.
func importsSettled(node corev1.Node, host v1alpha1.Host, now time.Time) (bool, time.Duration) {
	if !slices.ContainsFunc(node.Spec.Taints, func(t corev1.Taint) bool { return t.Key == roles.ImagesImportingTaint }) {
		return false, 0
	}
	if now.Sub(node.CreationTimestamp.Time) >= importsMaxWait {
		ctrl.Log.WithName("host").Info("lifting the images-importing taint: the agent did not report the import", "node", node.Name, "after", importsMaxWait)
		return true, 0
	}
	reported := host.Status.ReportedAt != nil && !host.Status.ReportedAt.Time.Before(node.CreationTimestamp.Time)
	importing := slices.ContainsFunc(host.Status.Conditions, func(c metav1.Condition) bool {
		return c.Type == v1alpha1.ConditionImagesImported && c.Reason == v1alpha1.ReasonImagesImporting
	})
	if reported && !importing {
		return true, 0
	}
	return false, importsPoll
}

func (r *HostReconciler) ensureAdoptDevices(ctx context.Context, host v1alpha1.Host, cluster v1alpha1.Cluster) (v1alpha1.Host, error) {
	devices := v1alpha1.AdoptHostDevices(cluster.Spec.Storage.Adopt, host.Name)
	if len(host.Spec.Storage.Devices) > 0 || len(devices) == 0 {
		return host, nil
	}
	updated := *host.DeepCopy()
	updated.Spec.Storage.Devices = devices
	if err := r.Client.Update(ctx, &updated); err != nil {
		return host, err
	}
	return updated, nil
}

func (r *HostReconciler) allHostRequests(ctx context.Context) []reconcile.Request {
	var hosts v1alpha1.HostList
	if err := r.Client.List(ctx, &hosts); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(hosts.Items))
	for _, host := range hosts.Items {
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: host.Name}})
	}
	return requests
}

func (r *HostReconciler) createHostFromNode(ctx context.Context, name string) error {
	var node corev1.Node
	if err := r.Client.Get(ctx, client.ObjectKey{Name: name}, &node); err != nil {
		return client.IgnoreNotFound(err)
	}
	nodeRoles := roles.FromLabels(node.Labels)
	if len(nodeRoles) == 0 {
		return nil
	}
	cluster, err := r.cluster(ctx)
	if err != nil {
		return err
	}
	devices := v1alpha1.AdoptHostDevices(cluster.Spec.Storage.Adopt, name)
	host := &v1alpha1.Host{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{v1alpha1.LabelKind: "Host", v1alpha1.LabelName: name}}, Spec: v1alpha1.HostSpec{Roles: nodeRoles, Storage: v1alpha1.HostStorageSpec{Devices: devices}}}
	return client.IgnoreAlreadyExists(r.Client.Create(ctx, host))
}

func (r *HostReconciler) requireClusterForExistingConfig(ctx context.Context, host v1alpha1.Host, cluster v1alpha1.Cluster) error {
	if cluster.Name != "" {
		return nil
	}
	err := r.Client.Get(ctx, client.ObjectKey{Name: host.Name}, &v1alpha1.HostConfig{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("the Cluster object is not readable, the HostConfig of %s is kept as it is", host.Name)
}

func (r *HostReconciler) updateStatus(ctx context.Context, host v1alpha1.Host, next v1alpha1.HostStatus) error {
	if hostStatusEqual(host.Status, next) {
		return nil
	}
	host.Status = next
	return r.Client.Status().Update(ctx, &host)
}

func hostStatus(host v1alpha1.Host, node *corev1.Node, ready metav1.ConditionStatus, reason, message string) v1alpha1.HostStatus {
	status := host.Status
	status.Conditions = slices.Clone(host.Status.Conditions)
	status.ObservedGeneration = host.Generation
	status.KubernetesVersion = ""
	if node != nil {
		status.KubernetesVersion = node.Status.NodeInfo.KubeletVersion
	}
	v1alpha1.SetCondition(&status.Conditions, metav1.Condition{Type: v1alpha1.ConditionReady, Status: ready, Reason: reason, Message: message, ObservedGeneration: host.Generation})
	return status
}

func hostStatusEqual(a, b v1alpha1.HostStatus) bool {
	if a.ObservedGeneration != b.ObservedGeneration || a.KubernetesVersion != b.KubernetesVersion || len(a.Conditions) != len(b.Conditions) {
		return false
	}
	for i := range a.Conditions {
		if a.Conditions[i].Type != b.Conditions[i].Type || a.Conditions[i].Status != b.Conditions[i].Status || a.Conditions[i].Reason != b.Conditions[i].Reason || a.Conditions[i].Message != b.Conditions[i].Message {
			return false
		}
	}
	return true
}

func (r *HostReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.Host{}).
		Owns(&v1alpha1.HostConfig{}).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: obj.GetName()}}}
		})).
		Watches(&v1alpha1.Cluster{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
			return r.allHostRequests(ctx)
		})).
		Complete(r)
}

// restartImagePulls deletes the pods of a node that wait in ErrImagePull or
// ImagePullBackOff when its images-importing taint goes. The DaemonSet pods
// of the network tolerate every taint and start before k0s has imported the
// bundle, on a host that cannot reach the registry their first pulls fail,
// and kubelet then waits up to 5 minutes before it tries the image again,
// though containerd has it. Their controllers start new pods at once.
func (r *HostReconciler) restartImagePulls(ctx context.Context, nodeName string) error {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	var pods corev1.PodList
	if err := reader.List(ctx, &pods, client.MatchingFields{"spec.nodeName": nodeName}); err != nil {
		return err
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.DeletionTimestamp != nil || metav1.GetControllerOf(pod) == nil || !waitsForImagePull(pod) {
			continue
		}
		ctrl.Log.WithName("host").Info("restarting a pod that waits for an image pull after the import", "node", nodeName, "pod", pod.Namespace+"/"+pod.Name)
		if err := r.Client.Delete(ctx, pod, client.GracePeriodSeconds(0)); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

func waitsForImagePull(pod *corev1.Pod) bool {
	for _, status := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses) {
		if waiting := status.State.Waiting; waiting != nil && (waiting.Reason == "ErrImagePull" || waiting.Reason == "ImagePullBackOff") {
			return true
		}
	}
	return false
}
