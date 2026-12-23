package registry

import (
	"context"
	"encoding/json"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/hostruntime"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const (
	certificateSecret = "registry-public-tls"
	certificateCAKey  = "ca.crt"
	tlsModeSetting    = "platform.tls-mode"
)

// HostConfigReconciler tells the hosts, the builds and the image imports
// which CA signs the certificate of the registry. A certificate of a public
// CA has no ca.crt and needs no entry.
type HostConfigReconciler struct {
	Client client.Client
}

func (r *HostConfigReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	registry, _, ok, err := available(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	def, _ := settings.Lookup(hostSetting)
	mirrors := []host.Mirror{}
	requeue := steadyRequeue
	// The host names a directory on every host.
	if ok && def.Validate(registry) == nil {
		var certificate corev1.Secret
		err := r.Client.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: certificateSecret}, &certificate)
		if err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		if ca := certificate.Data[certificateCAKey]; len(ca) > 0 {
			mirrors = append(mirrors, host.Mirror{Registry: registry, CA: string(ca)})
		}
		values, err := settings.Effective(ctx, r.Client)
		if err != nil {
			return ctrl.Result{}, err
		}
		if len(mirrors) == 0 && values[tlsModeSetting] != "LetsEncrypt" {
			requeue = pendingRequeue
		}
	}
	data, err := json.Marshal(mirrors)
	if err != nil {
		return ctrl.Result{}, err
	}
	secret := &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Namespace: release.SystemNamespace, Name: hostruntime.RegistriesSecret},
		Data:       map[string][]byte{hostruntime.RegistriesKey: data},
	}
	if err := ssa.Apply(ctx, r.Client, secret, fieldManager); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// SetupWithManager does not watch the certificate: the operator watches
// Secrets in its own namespace only. The requeue picks up a new or renewed CA.
func (r *HostConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	toAddon := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: addons.Registry}}}
	})
	named := predicate.NewPredicateFuncs(func(obj client.Object) bool { return obj.GetName() == addons.Registry })
	inputs := predicate.NewPredicateFuncs(func(obj client.Object) bool { return watchedSetting(obj) || obj.GetName() == tlsModeSetting })
	return ctrl.NewControllerManagedBy(mgr).Named("registry-hosts").
		For(&platformv1.Addon{}, builder.WithPredicates(named, predicate.GenerationChangedPredicate{})).
		Watches(&platformv1.Setting{}, toAddon, builder.WithPredicates(inputs)).
		Complete(r)
}
