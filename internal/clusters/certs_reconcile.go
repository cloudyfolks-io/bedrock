package clusters

import (
	"context"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

// CertificatesObserved is what the renewal of the control plane
// certificates writes into the status.
type CertificatesObserved struct {
	Observed     bool
	Certificates []computev1.KubernetesCertificateStatus
	Renewal      *computev1.KubernetesCertificateRenewal
	RenewedAt    *metav1.Time
	Condition    *metav1.Condition
	RequeueAfter time.Duration
}

func (r *Reconciler) controlledK0smotron(ctx context.Context, cluster computev1.KubernetesCluster) (*unstructured.Unstructured, error) {
	k0s := &unstructured.Unstructured{}
	k0s.SetGroupVersionKind(clusterGVK)
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: cluster.Name}, k0s)
	if apierrors.IsNotFound(err) || notFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !metav1.IsControlledBy(k0s, &cluster) {
		return nil, nil
	}
	return k0s, nil
}

func (r *Reconciler) secretCerts(ctx context.Context, namespace string, names []string, k0s *unstructured.Unstructured) ([]secretCert, error) {
	certs := make([]secretCert, 0, len(names))
	for _, name := range names {
		cert := secretCert{Name: name}
		var secret corev1.Secret
		err := r.secretReader().Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &secret)
		if err != nil && !apierrors.IsNotFound(err) {
			return nil, err
		}
		if err == nil && secret.DeletionTimestamp.IsZero() {
			cert.Exists, cert.Owned, cert.Created = true, metav1.IsControlledBy(&secret, k0s), secret.CreationTimestamp.Time
			cert.NotAfter, _ = parseNotAfter(secret.Data[corev1.TLSCertKey])
		}
		certs = append(certs, cert)
	}
	return certs, nil
}

func (r *Reconciler) podStates(ctx context.Context, namespace, statefulSet string, names []string) ([]podState, error) {
	states := make([]podState, 0, len(names))
	for _, name := range names {
		state := podState{Name: name}
		var pod corev1.Pod
		err := r.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &pod)
		if err != nil && !apierrors.IsNotFound(err) {
			return nil, err
		}
		owner := metav1.GetControllerOf(&pod)
		if err == nil && owner != nil && owner.Kind == "StatefulSet" && owner.Name == statefulSet {
			state.Exists, state.UID, state.Ready, state.Terminating = true, string(pod.UID), podReady(pod), !pod.DeletionTimestamp.IsZero()
			state.Created, state.Started = pod.CreationTimestamp.Time, k0sStarted(pod)
		}
		states = append(states, state)
	}
	return states, nil
}

// k0sStarted is the start of the controller container: k0s signs its leaf
// certificates when it starts.
func k0sStarted(pod corev1.Pod) time.Time {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == controlPlaneContainer && status.State.Running != nil {
			return status.State.Running.StartedAt.Time
		}
	}
	if pod.Status.StartTime != nil {
		return pod.Status.StartTime.Time
	}
	return pod.CreationTimestamp.Time
}

// statefulSet reads a StatefulSet of k0smotron, or returns nil when it
// does not exist.
func (r *Reconciler) statefulSet(ctx context.Context, namespace, name string) (*appsv1.StatefulSet, error) {
	var sts appsv1.StatefulSet
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &sts)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &sts, nil
}

// rollingOut tells if the StatefulSet controller replaces the pods of the
// set with a new revision of its template.
func rollingOut(sts *appsv1.StatefulSet) bool {
	return sts != nil && sts.Status.UpdateRevision != "" && sts.Status.CurrentRevision != sts.Status.UpdateRevision
}

func (r *Reconciler) k0smotronAvailable(ctx context.Context) (bool, error) {
	var deployment appsv1.Deployment
	err := r.reader().Get(ctx, client.ObjectKey{Namespace: K0smotronNamespace, Name: K0smotronDeployment}, &deployment)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil && deployment.DeletionTimestamp.IsZero() && deployment.Status.AvailableReplicas > 0, err
}

func (r *Reconciler) certificateView(ctx context.Context, cluster computev1.KubernetesCluster, k0s *unstructured.Unstructured) (certificateView, error) {
	replicas, highlyAvailable := Replicas(cluster.Spec), HighlyAvailable(cluster.Spec)
	var view certificateView
	var err error
	if highlyAvailable {
		if view.Leaf, err = r.secretCerts(ctx, cluster.Namespace, EtcdLeafSecretNames(cluster.Name), k0s); err != nil {
			return view, err
		}
		if view.Etcd, err = r.podStates(ctx, cluster.Namespace, EtcdStatefulSetName(cluster.Name), EtcdPodNames(cluster.Name, replicas)); err != nil {
			return view, err
		}
		if view.K0smotronAvailable, err = r.k0smotronAvailable(ctx); err != nil {
			return view, err
		}
		etcd, err := r.statefulSet(ctx, cluster.Namespace, EtcdStatefulSetName(cluster.Name))
		if err != nil {
			return view, err
		}
		if etcd != nil {
			view.EtcdRolling = rollingOut(etcd)
			if requested, err := time.Parse(time.RFC3339, etcd.Annotations[AnnotationEtcdCertificatesRequested]); err == nil {
				view.LastPoke = requested
			}
		}
	}
	if view.CAs, err = r.secretCerts(ctx, cluster.Namespace, CASecretNames(cluster.Name, highlyAvailable), k0s); err != nil {
		return view, err
	}
	if view.ControlPlane, err = r.podStates(ctx, cluster.Namespace, StatefulSetName(cluster.Name), ControlPlanePodNames(cluster.Name, replicas)); err != nil {
		return view, err
	}
	controlPlane, err := r.statefulSet(ctx, cluster.Namespace, StatefulSetName(cluster.Name))
	if err != nil {
		return view, err
	}
	view.ControlPlaneRolling = rollingOut(controlPlane)
	return view, nil
}

func (r *Reconciler) renewalEnabled(ctx context.Context) (bool, error) {
	var setting platformv1.Setting
	err := r.Client.Get(ctx, client.ObjectKey{Name: certificateSettingKey}, &setting)
	if err != nil && !notFound(err) {
		return false, err
	}
	return setting.Spec.Value != "false", nil
}

// otherRenewing names another cluster whose renewal runs: Bedrock renews
// one cluster at a time. It reads the API, not the cache, so two clusters
// do not start in a row.
func (r *Reconciler) otherRenewing(ctx context.Context, cluster computev1.KubernetesCluster) (string, error) {
	var list computev1.KubernetesClusterList
	if err := r.reader().List(ctx, &list); err != nil {
		return "", err
	}
	for _, other := range list.Items {
		if other.Status.CertificateRenewal != nil && (other.Namespace != cluster.Namespace || other.Name != cluster.Name) {
			return other.Namespace + "/" + other.Name, nil
		}
	}
	return "", nil
}

// certificates reads the certificates of the control plane, decides the
// next renewal step and runs it. A step that moves to another phase only
// writes the phase; its action runs in the next reconcile, after the
// status holds it.
func (r *Reconciler) certificates(ctx context.Context, cluster computev1.KubernetesCluster, gate *Gate, observed Observed) (CertificatesObserved, error) {
	k0s, err := r.controlledK0smotron(ctx, cluster)
	if err != nil || k0s == nil {
		return CertificatesObserved{}, err
	}
	view, err := r.certificateView(ctx, cluster, k0s)
	if err != nil {
		return CertificatesObserved{}, err
	}
	enabled, err := r.renewalEnabled(ctx)
	if err != nil {
		return CertificatesObserved{}, err
	}
	now := r.now()
	in := renewalInput{
		Now: now, Enabled: enabled, HighlyAvailable: HighlyAvailable(cluster.Spec), Replicas: Replicas(cluster.Spec),
		Healthy: gate == nil && observed.ControlPlane.Ready, View: view, Current: cluster.Status.CertificateRenewal,
	}
	if in.Current == nil && dueReason(in) != "" {
		if in.OtherRenewing, err = r.otherRenewing(ctx, cluster); err != nil {
			return CertificatesObserved{}, err
		}
	}
	step := nextRenewal(in)
	if !step.changed(in.Current) {
		if err := r.runRenewal(ctx, cluster, &step, now); err != nil {
			return CertificatesObserved{}, err
		}
	}
	result := CertificatesObserved{Observed: true, Certificates: certificateStatuses(view), Renewal: step.Renewal, RenewedAt: cluster.Status.CertificatesRenewedAt, Condition: renewalCondition(step)}
	if step.Finished {
		result.Renewal, result.RenewedAt = nil, &metav1.Time{Time: now}
		logf.FromContext(ctx).Info("renewed the control plane certificates", "cluster", client.ObjectKeyFromObject(&cluster))
	}
	if result.Renewal != nil || step.Finished {
		result.RequeueAfter = renewalRequeue
	}
	return result, nil
}

func (r *Reconciler) runRenewal(ctx context.Context, cluster computev1.KubernetesCluster, step *renewalStep, now time.Time) error {
	log := logf.FromContext(ctx).WithValues("cluster", client.ObjectKeyFromObject(&cluster))
	for _, name := range step.Delete {
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cluster.Namespace, Name: name}}
		if err := r.Client.Delete(ctx, secret); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete the Secret %s: %w", name, err)
		}
		log.Info("deleted an etcd certificate Secret so k0smotron signs it again", "secret", name)
	}
	if step.Poke {
		if err := r.requestEtcdCertificates(ctx, cluster, now); err != nil {
			return err
		}
	}
	if step.Evict == "" {
		return nil
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: cluster.Namespace, Name: step.Evict}}
	err := r.Client.SubResource("eviction").Create(ctx, pod, &policyv1.Eviction{ObjectMeta: metav1.ObjectMeta{Namespace: cluster.Namespace, Name: step.Evict}})
	switch {
	case apierrors.IsTooManyRequests(err):
		*step = waiting(step.Renewal, "the disruption budget refuses the eviction of the pod %s", step.Evict)
	case apierrors.IsNotFound(err):
	case err != nil:
		return fmt.Errorf("evict the pod %s: %w", step.Evict, err)
	default:
		log.Info("evicted a pod to renew its certificates", "pod", step.Evict)
	}
	return nil
}

// requestEtcdCertificates makes k0smotron reconcile the cluster, so it signs
// the missing etcd Secrets. It annotates the metadata of the etcd
// StatefulSet, never the k0smotron Cluster: k0smotron v2.1.0 copies the
// annotations of the Cluster into the pod template of the control plane,
// so a change there rolls the control plane outside the phases and around
// the disruption budget.
func (r *Reconciler) requestEtcdCertificates(ctx context.Context, cluster computev1.KubernetesCluster, now time.Time) error {
	name := EtcdStatefulSetName(cluster.Name)
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: cluster.Namespace, Name: name}}
	patch := fmt.Appendf(nil, `{"metadata":{"annotations":{%q:%q}}}`, AnnotationEtcdCertificatesRequested, now.UTC().Format(time.RFC3339))
	if err := r.Client.Patch(ctx, sts, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return fmt.Errorf("ask k0smotron to sign the etcd certificates through the StatefulSet %s: %w", name, err)
	}
	return nil
}
