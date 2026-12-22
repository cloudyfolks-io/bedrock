package native

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
	"github.com/cloudyfolks-io/bedrock/internal/platform"
	"github.com/cloudyfolks-io/bedrock/internal/registry/token"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const (
	ConditionRuntime = "RuntimeReady"
	steadyRequeue    = 5 * time.Minute
	pendingRequeue   = 15 * time.Second
	hostSetting      = "registry-native.host"
	cacheHostSetting = "registry-native.cache-host"
	bucketSetting    = "registry-native.bucket"
)

var registryDeployments = []string{"registry", "registry-cache"}

// PlatformReconciler makes what the add-on manifests mount but cannot hold:
// the namespace, the token signing keys and their JWKS, the shared HTTP
// secret, and the object store identity and bucket.
type PlatformReconciler struct {
	Client   client.Client
	S3       *s3.Client
	Endpoint string
	Random   io.Reader
}

func (r *PlatformReconciler) random() io.Reader {
	if r.Random != nil {
		return r.Random
	}
	return rand.Reader
}

// available reports the public hosts of an enabled add-on.
func available(ctx context.Context, c client.Reader) (host, cacheHost string, ok bool, err error) {
	var addon platformv1.Addon
	err = c.Get(ctx, client.ObjectKey{Name: addons.RegistryNative}, &addon)
	if apierrors.IsNotFound(err) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	values, err := settings.Effective(ctx, c)
	if err != nil {
		return "", "", false, err
	}
	host = values[hostSetting]
	if values["registry-native.cache-upstream"] != "" {
		cacheHost = values[cacheHostSetting]
	}
	return host, cacheHost, addon.Spec.Enabled && host != "", nil
}

func (r *PlatformReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	var addon platformv1.Addon
	err := r.Client.Get(ctx, client.ObjectKey{Name: addons.RegistryNative}, &addon)
	if apierrors.IsNotFound(err) || (err == nil && !addon.Spec.Enabled) {
		return ctrl.Result{RequeueAfter: steadyRequeue}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	condition := metav1.Condition{Type: ConditionRuntime, Status: metav1.ConditionTrue, Reason: "Ready", Message: "the registry keys and its bucket exist", ObservedGeneration: addon.Generation}
	requeue := steadyRequeue
	if reason, err := r.converge(ctx, addon); err != nil {
		if reason == "" {
			return ctrl.Result{}, err
		}
		condition.Status, condition.Reason, condition.Message = metav1.ConditionFalse, reason, err.Error()
		requeue = pendingRequeue
	}
	live := meta.FindStatusCondition(addon.Status.Conditions, ConditionRuntime)
	if live == nil || live.Status != condition.Status || live.Reason != condition.Reason || live.Message != condition.Message {
		conditions := []metav1.Condition{}
		commonv1.SetCondition(&conditions, condition)
		status := &platformv1.Addon{
			TypeMeta:   metav1.TypeMeta{APIVersion: platformv1.GroupVersion.String(), Kind: "Addon"},
			ObjectMeta: metav1.ObjectMeta{Name: addon.Name},
			Status:     platformv1.AddonStatus{CommonStatus: commonv1.CommonStatus{Conditions: conditions}},
		}
		if err := ssa.ApplyStatus(ctx, r.Client, status, fieldManager); err != nil {
			logf.FromContext(ctx).Error(err, "write the native registry runtime condition")
		}
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// converge returns a reason with an error that the administrator can fix or
// that passes with time. An error without a reason is retried with backoff.
func (r *PlatformReconciler) converge(ctx context.Context, addon platformv1.Addon) (string, error) {
	values, err := settings.Effective(ctx, r.Client)
	if err != nil {
		return "", err
	}
	def, _ := settings.Lookup(bucketSetting)
	bucket := values[bucketSetting]
	if err := def.Validate(bucket); err != nil || bucket == "" {
		return "InvalidSettings", fmt.Errorf("setting %s is not a bucket name", bucketSetting)
	}
	namespace := &corev1.Namespace{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{Name: Namespace, Labels: map[string]string{commonv1.LabelKind: "Addon", commonv1.LabelName: addons.RegistryNative}},
	}
	if err := ssa.Apply(ctx, r.Client, namespace, fieldManager); err != nil {
		return "", err
	}
	if err := r.ensureHTTPSecret(ctx); err != nil {
		return "", err
	}
	jwks, waits := r.ensureKeys(ctx, addon.Annotations[AnnotationRotate])
	if waits != nil && !errors.Is(waits, errRotationWaits) {
		return "", waits
	}
	if err := r.restartOnTrustChange(ctx, jwks); err != nil {
		return "", err
	}
	if reason, err := r.ensureStore(ctx, bucket); err != nil {
		return reason, err
	}
	if waits != nil {
		return "RotationPending", waits
	}
	return "", nil
}

func (r *PlatformReconciler) ensureHTTPSecret(ctx context.Context) error {
	var live corev1.Secret
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: HTTPSecret}, &live)
	if err == nil && len(live.Data[HTTPSecretKey]) >= passwordBytes {
		return nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	raw := make([]byte, passwordBytes)
	if _, err := io.ReadFull(r.random(), raw); err != nil {
		return err
	}
	secret := &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: HTTPSecret},
		Data:       map[string][]byte{HTTPSecretKey: []byte(hex.EncodeToString(raw))},
	}
	return ssa.Apply(ctx, r.Client, secret, fieldManager)
}

func seedKey(seed []byte) (ed25519.PublicKey, bool) {
	if len(seed) != ed25519.SeedSize {
		return nil, false
	}
	return ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey), true
}

// rotateKeys keeps three seeds. Every registry already trusts "next" before
// it signs a token, and still trusts "previous" until its tokens have
// expired, so a rotation never rejects a valid token.
func rotateKeys(live map[string][]byte, handled, requested string, random io.Reader) (map[string][]byte, bool, error) {
	fresh := func() ([]byte, error) {
		seed := make([]byte, ed25519.SeedSize)
		_, err := io.ReadFull(random, seed)
		return seed, err
	}
	data := map[string][]byte{}
	changed := false
	for _, name := range []string{KeyCurrent, KeyNext} {
		data[name] = live[name]
		if _, ok := seedKey(data[name]); !ok {
			seed, err := fresh()
			if err != nil {
				return nil, false, err
			}
			data[name], changed = seed, true
		}
	}
	if _, ok := seedKey(live[KeyPrevious]); ok {
		data[KeyPrevious] = live[KeyPrevious]
	}
	// New keys carry the pending request: there is nothing older to retire.
	if !changed && requested != "" && requested != handled {
		seed, err := fresh()
		if err != nil {
			return nil, false, err
		}
		data[KeyPrevious], data[KeyCurrent], data[KeyNext] = data[KeyCurrent], data[KeyNext], seed
		changed = true
	}
	if bytes.Equal(data[KeyCurrent], data[KeyNext]) {
		return nil, false, errors.New("the random source repeated a registry token key")
	}
	return data, changed, nil
}

func trustOf(keys map[string][]byte) ([]byte, error) {
	var public []ed25519.PublicKey
	for _, name := range []string{KeyCurrent, KeyNext, KeyPrevious} {
		if key, ok := seedKey(keys[name]); ok {
			public = append(public, key)
		}
	}
	return token.JWKS(public...)
}

var errRotationWaits = errors.New("the key rotation waits until every registry has loaded the published keys")

func trustHash(jwks []byte) string {
	sum := sha256.Sum256(jwks)
	return hex.EncodeToString(sum[:])
}

// ensureKeys returns the published JWKS. It returns errRotationWaits with the
// JWKS when a requested rotation must wait.
func (r *PlatformReconciler) ensureKeys(ctx context.Context, requested string) ([]byte, error) {
	var live corev1.Secret
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: KeysSecret}, &live)
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}
	handled := live.Annotations[AnnotationRotate]
	var waits error
	if published, err := trustOf(live.Data); err == nil && requested != handled {
		// A registry that still runs with an older JWKS does not know "next".
		rolled, err := r.trustRolledOut(ctx, trustHash(published))
		if err != nil {
			return nil, err
		}
		if !rolled {
			requested, waits = handled, errRotationWaits
		}
	}
	data, changed, err := rotateKeys(live.Data, handled, requested, r.random())
	if err != nil {
		return nil, err
	}
	jwks, err := trustOf(data)
	if err != nil {
		return nil, err
	}
	// Publish the trust before the keys. If the second write is lost, the old
	// signing key is still in the new JWKS and the next pass rotates again.
	trust := &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: JWKSConfigMap},
		Data:       map[string]string{JWKSFile: string(jwks)},
	}
	if err := ssa.Apply(ctx, r.Client, trust, fieldManager); err != nil {
		return nil, err
	}
	if changed || handled != requested {
		secret := &corev1.Secret{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
			ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: KeysSecret, Annotations: map[string]string{AnnotationRotate: requested}},
			Data:       data,
		}
		if err := ssa.Apply(ctx, r.Client, secret, fieldManager); err != nil {
			return nil, err
		}
	}
	return jwks, waits
}

func (r *PlatformReconciler) trustRolledOut(ctx context.Context, want string) (bool, error) {
	for _, name := range registryDeployments {
		var deployment appsv1.Deployment
		err := r.Client.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: name}, &deployment)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		replicas := int32(1)
		if deployment.Spec.Replicas != nil {
			replicas = *deployment.Spec.Replicas
		}
		status := deployment.Status
		if deployment.Spec.Template.Annotations[AnnotationJWKS] != want || status.ObservedGeneration < deployment.Generation ||
			status.UpdatedReplicas != replicas || status.Replicas != replicas || status.AvailableReplicas != replicas {
			return false, nil
		}
	}
	return true, nil
}

// restartOnTrustChange rolls the registries when the JWKS changes, because
// Distribution reads the file only when it starts.
func (r *PlatformReconciler) restartOnTrustChange(ctx context.Context, jwks []byte) error {
	want := trustHash(jwks)
	for _, name := range registryDeployments {
		var deployment appsv1.Deployment
		err := r.Client.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: name}, &deployment)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		if deployment.Spec.Template.Annotations[AnnotationJWKS] == want {
			continue
		}
		before := deployment.DeepCopy()
		if deployment.Spec.Template.Annotations == nil {
			deployment.Spec.Template.Annotations = map[string]string{}
		}
		deployment.Spec.Template.Annotations[AnnotationJWKS] = want
		if err := r.Client.Patch(ctx, &deployment, client.MergeFrom(before), client.FieldOwner(fieldManager)); err != nil {
			return err
		}
	}
	return nil
}

func (r *PlatformReconciler) ensureStore(ctx context.Context, bucket string) (string, error) {
	identity := platform.Identity{
		Store:           objectstorage.Store(),
		Name:            StoreIdentity,
		TargetNamespace: Namespace,
		AccessKeyNames:  []string{StoreAccessKey},
		SecretKeyNames:  []string{StoreSecretKey},
		Manager:         fieldManager,
	}
	ready, err := platform.EnsureStoreIdentity(ctx, r.Client, identity)
	if meta.IsNoMatchError(err) {
		return "MissingCRD", err
	}
	if err != nil {
		return "", err
	}
	if !ready {
		return "StorePending", errors.New("the object store identity is not ready")
	}
	var target corev1.Secret
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: StoreIdentity}, &target); err != nil {
		return "", err
	}
	keys := s3.Credentials{AccessKey: string(target.Data[StoreAccessKey]), SecretKey: string(target.Data[StoreSecretKey])}
	err = platform.EnsureStoreBucket(ctx, r.S3, r.Endpoint, objectstorage.Region, keys, bucket)
	if s3.IsCode(err, s3.BucketAlreadyExists) {
		return "BucketNotOwned", errors.New("the bucket exists and another identity owns it")
	}
	if s3.IsUnavailable(err) {
		return "StorePending", errors.New("the object store does not answer")
	}
	return "", err
}

func watchedSetting(obj client.Object) bool {
	return strings.HasPrefix(obj.GetName(), "registry-native.")
}

func (r *PlatformReconciler) SetupWithManager(mgr ctrl.Manager) error {
	toAddon := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: addons.RegistryNative}}}
	})
	named := predicate.NewPredicateFuncs(func(obj client.Object) bool { return obj.GetName() == addons.RegistryNative })
	return ctrl.NewControllerManagedBy(mgr).Named("registry-native-platform").
		For(&platformv1.Addon{}, builder.WithPredicates(named, predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}))).
		Watches(&platformv1.Setting{}, toAddon, builder.WithPredicates(predicate.NewPredicateFuncs(watchedSetting))).
		Complete(r)
}

// SetupWithManager adds the controllers of the native registry.
func SetupWithManager(mgr ctrl.Manager) error {
	runtime := &PlatformReconciler{Client: mgr.GetClient(), S3: &s3.Client{}, Endpoint: objectstorage.Endpoint}
	if err := runtime.SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&RegistryReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
		return err
	}
	return (&CredentialReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr)
}
