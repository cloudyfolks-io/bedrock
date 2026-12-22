package clusters

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

// applyJoinSecret writes the join Secret of a worker. A Secret with the name
// that the cluster does not control is a name conflict: the cluster never
// writes into an object of someone else, such as the token Secret of
// k0smotron or a Secret of the tenant.
func (r *Reconciler) applyJoinSecret(ctx context.Context, cluster computev1.KubernetesCluster, secret *corev1.Secret) error {
	var existing corev1.Secret
	err := r.secretReader().Get(ctx, client.ObjectKeyFromObject(secret), &existing)
	if err == nil && !metav1.IsControlledBy(&existing, &cluster) {
		return nameConflict{Kind: "Secret", Name: secret.Name}
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return ssa.Apply(ctx, r.Client, secret, computev1.KubernetesClusterFieldManager)
}

// legacyJoinSecret is the join Secret that an older Bedrock wrote under the
// name of the Secret of the worker VM. It is nil when no such Secret exists
// or when the cluster does not control it: a Secret that the VM owns is the
// VM's own and stays.
func (r *Reconciler) legacyJoinSecret(ctx context.Context, cluster computev1.KubernetesCluster, worker string) (*corev1.Secret, error) {
	var secret corev1.Secret
	err := r.secretReader().Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: LegacyJoinSecretName(cluster.Name, worker)}, &secret)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !metav1.IsControlledBy(&secret, &cluster) || ownedByKind(&secret, "VirtualMachine") {
		return nil, nil
	}
	return &secret, nil
}

func ownedByKind(obj metav1.Object, kind string) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Kind == kind && ref.APIVersion == bedrockapi.GroupVersionOf(kind).String() {
			return true
		}
	}
	return false
}

// deleteLegacyJoinSecret deletes the legacy join Secret of a worker, so that
// the VirtualMachine controller can write its own Secret with that name.
func (r *Reconciler) deleteLegacyJoinSecret(ctx context.Context, cluster computev1.KubernetesCluster, worker string) error {
	legacy, err := r.legacyJoinSecret(ctx, cluster, worker)
	if err != nil || legacy == nil {
		return err
	}
	return deleteExact(ctx, r.Client, legacy)
}

// migrateJoinSecret moves the cloud-init data of a worker that an older
// Bedrock made from the legacy Secret to the join Secret and deletes the
// legacy Secret. The worker VM then points at the join Secret.
func (r *Reconciler) migrateJoinSecret(ctx context.Context, cluster computev1.KubernetesCluster, worker string, labels map[string]string) error {
	legacy, err := r.legacyJoinSecret(ctx, cluster, worker)
	if err != nil || legacy == nil {
		return err
	}
	if userData := legacy.Data[vmUserDataKey]; len(userData) > 0 {
		if err := r.applyJoinSecret(ctx, cluster, joinSecret(cluster, worker, userData, labels)); err != nil {
			return fmt.Errorf("move the cloud-init secret of %s: %w", worker, err)
		}
	}
	return deleteExact(ctx, r.Client, legacy)
}

// deleteExact deletes the object that was read and not a new one with the
// same name.
func deleteExact(ctx context.Context, c client.Client, secret *corev1.Secret) error {
	var options []client.DeleteOption
	if uid := secret.UID; uid != "" {
		options = append(options, client.Preconditions{UID: &uid})
	}
	return client.IgnoreNotFound(c.Delete(ctx, secret, options...))
}
