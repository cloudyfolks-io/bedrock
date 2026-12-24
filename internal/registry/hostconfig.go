package registry

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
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
// which CA signs the certificate of the registry, and the hosts through which
// mirrors they pull. A certificate of a public CA has no ca.crt.
type HostConfigReconciler struct {
	Client client.Client
}

func (r *HostConfigReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	registry, ok, err := available(ctx, r.Client)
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
		} else {
			// containerd needs the CA of the registry to reach a mirror too.
			ca := ""
			if len(mirrors) > 0 {
				ca = mirrors[0].CA
			}
			upstreams, waiting, err := r.upstreams(ctx, registry, ca)
			if err != nil {
				return ctrl.Result{}, err
			}
			mirrors = append(mirrors, upstreams...)
			if waiting {
				requeue = pendingRequeue
			}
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

// upstreams returns the entries of the mirrors through which every Host
// pulls: those that are Ready and open to all. waiting says that the password
// of the Hosts is not there yet.
func (r *HostConfigReconciler) upstreams(ctx context.Context, registry, ca string) ([]host.Mirror, bool, error) {
	var list registryv1.RegistryMirrorList
	if err := r.Client.List(ctx, &list); err != nil {
		return nil, false, err
	}
	open := slices.DeleteFunc(list.Items, func(mirror registryv1.RegistryMirror) bool {
		return !openToAll(&mirror) || !mirror.DeletionTimestamp.IsZero() || mirror.Status.Endpoint == "" ||
			!commonv1.IsConditionTrue(mirror.Status.Conditions, commonv1.ConditionReady)
	})
	if len(open) == 0 {
		return nil, false, nil
	}
	password, err := HostsPassword(r.Client)(ctx)
	if err != nil || password == "" {
		return nil, true, err
	}
	var cluster platformv1.Cluster
	if err := r.Client.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); client.IgnoreNotFound(err) != nil {
		return nil, false, err
	}
	slices.SortFunc(open, func(a, b registryv1.RegistryMirror) int { return strings.Compare(a.Name, b.Name) })
	authorization := "Basic " + base64.StdEncoding.EncodeToString([]byte(MirrorHostsUser+":"+password))
	entries := make([]host.Mirror, 0, len(open))
	for _, mirror := range open {
		entries = append(entries, host.Mirror{
			Registry: mirror.Spec.Upstream, Endpoint: "https://" + registry + "/v2/mirrors/" + mirror.Name,
			Authorization: authorization, CA: ca, Fallback: cluster.Spec.Registry.Mirror,
		})
	}
	return entries, false, nil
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
		Watches(&platformv1.Cluster{}, toAddon, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&registryv1.RegistryMirror{}, toAddon).
		Complete(r)
}
