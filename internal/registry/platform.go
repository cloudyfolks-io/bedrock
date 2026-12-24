package registry

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/config"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/admin"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
	"github.com/cloudyfolks-io/bedrock/internal/platform"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory"
	"github.com/cloudyfolks-io/bedrock/internal/registry/token"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const (
	ConditionRuntime = "RuntimeReady"
	steadyRequeue    = 5 * time.Minute
	pendingRequeue   = 15 * time.Second
	hostSetting      = "registry.host"
	bucketSetting    = "registry.bucket"
	maxSizeSetting   = "registry.max-size"
)

var registryDeployments = []string{"registry"}

// PlatformReconciler runs the registry: the namespace, the token signing keys
// and their JWKS, the shared HTTP secret, the workloads, and the object store
// identity and bucket. Turning the add-on off removes the workloads; the
// keys, the bucket and the namespace stay.
type PlatformReconciler struct {
	Client   client.Client
	S3       *s3.Client
	Endpoint string
	// Admin sets the quota of the bucket; nil means a new client.
	Admin  *admin.Client
	Random io.Reader
	// Release is the version of the embedded release. The workloads change
	// only when the cluster runs it.
	Release string
	// Image is the Distribution image; GateImage is the image of Bedrock.
	Image, GateImage string
	// State reads the garbage collection, its Job and the pods, without a
	// cache; nil means Client.
	State client.Reader
	Now   func() time.Time
	// Exclusive keeps the collector from starting while a purge runs.
	Exclusive *sync.RWMutex
	// Collected gets the blobs that are left after a garbage collection.
	Collected func(map[string]int64)
}

func (r *PlatformReconciler) random() io.Reader {
	if r.Random != nil {
		return r.Random
	}
	return rand.Reader
}

// available reports the public host of an enabled add-on.
func available(ctx context.Context, c client.Reader) (string, bool, error) {
	var addon platformv1.Addon
	err := c.Get(ctx, client.ObjectKey{Name: addons.Registry}, &addon)
	if apierrors.IsNotFound(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	values, err := settings.Effective(ctx, c)
	if err != nil {
		return "", false, err
	}
	host := values[hostSetting]
	return host, addon.Spec.Enabled && host != "", nil
}

func (r *PlatformReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	var addon platformv1.Addon
	err := r.Client.Get(ctx, client.ObjectKey{Name: addons.Registry}, &addon)
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	off := apierrors.IsNotFound(err) || !addon.Spec.Enabled
	// Before the workloads: a store that does not answer must not stall it.
	collection, again, err := r.collect(ctx, addon, off)
	if err != nil {
		return ctrl.Result{}, err
	}
	collected := collection.condition(addon.Generation)
	if off {
		known := meta.FindStatusCondition(addon.Status.Conditions, ConditionRuntime) != nil
		// The collector reads the store: the workloads go after it.
		if collection.Phase != phaseIdle {
			if known {
				r.report(ctx, addon, *meta.FindStatusCondition(addon.Status.Conditions, ConditionRuntime), collected)
			}
			return ctrl.Result{RequeueAfter: again}, nil
		}
		if err := r.remove(ctx); err != nil {
			return ctrl.Result{}, err
		}
		if known {
			r.report(ctx, addon, metav1.Condition{Type: ConditionRuntime, Status: metav1.ConditionFalse, Reason: "Disabled", Message: "the add-on is off", ObservedGeneration: addon.Generation}, collected)
		}
		return ctrl.Result{RequeueAfter: steadyRequeue}, nil
	}
	condition := metav1.Condition{Type: ConditionRuntime, Status: metav1.ConditionTrue, Reason: "Ready", Message: "the registry runs, and its keys and bucket exist", ObservedGeneration: addon.Generation}
	requeue := steadyRequeue
	if reason, err := r.converge(ctx, addon); err != nil {
		if reason == "" {
			return ctrl.Result{}, err
		}
		condition.Status, condition.Reason, condition.Message = metav1.ConditionFalse, reason, err.Error()
		requeue = pendingRequeue
	}
	// The next pass tries again: the registry works without this.
	if err := r.abortUploads(ctx); err != nil {
		logf.FromContext(ctx).Error(err, "remove the unfinished uploads")
	}
	r.report(ctx, addon, condition, collected)
	return ctrl.Result{RequeueAfter: min(requeue, again)}, nil
}

// report writes all conditions of the registry in one apply: a second one
// would remove those of the first.
func (r *PlatformReconciler) report(ctx context.Context, addon platformv1.Addon, reported ...metav1.Condition) {
	changed := false
	conditions := []metav1.Condition{}
	for _, condition := range reported {
		live := meta.FindStatusCondition(addon.Status.Conditions, condition.Type)
		if live == nil || live.Status != condition.Status || live.Reason != condition.Reason || live.Message != condition.Message || live.ObservedGeneration != condition.ObservedGeneration {
			changed = true
		}
		// The time of the last transition stays while the status does.
		if live != nil {
			conditions = append(conditions, *live)
		}
		commonv1.SetCondition(&conditions, condition)
	}
	if !changed {
		return
	}
	status := &platformv1.Addon{
		TypeMeta:   metav1.TypeMeta{APIVersion: platformv1.GroupVersion.String(), Kind: "Addon"},
		ObjectMeta: metav1.ObjectMeta{Name: addon.Name},
		Status:     platformv1.AddonStatus{CommonStatus: commonv1.CommonStatus{Conditions: conditions}},
	}
	if err := ssa.ApplyStatus(ctx, r.Client, status, fieldManager); err != nil {
		logf.FromContext(ctx).Error(err, "write the registry conditions")
	}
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
		ObjectMeta: metav1.ObjectMeta{Name: Namespace, Labels: map[string]string{commonv1.LabelKind: "Addon", commonv1.LabelName: addons.Registry}},
	}
	if err := ssa.Apply(ctx, r.Client, namespace, fieldManager); err != nil {
		return "", err
	}
	if err := r.ensureRandomSecret(ctx, HTTPSecret, HTTPSecretKey); err != nil {
		return "", err
	}
	if err := r.ensureRandomSecret(ctx, MirrorHostsSecret, MirrorHostsKey); err != nil {
		return "", err
	}
	// The gate may only patch it. An apply without data keeps the marks.
	state := &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: StateConfigMap},
	}
	if err := ssa.Apply(ctx, r.Client, state, fieldManager); err != nil {
		return "", err
	}
	jwks, waits := r.ensureKeys(ctx, addon.Annotations[AnnotationRotate])
	if waits != nil && !errors.Is(waits, errRotationWaits) && !errors.Is(waits, errRotationCollection) {
		return "", waits
	}
	pending, reason, err := r.ensureWorkloads(ctx, values, trustHash(jwks))
	if err != nil {
		return reason, err
	}
	if reason, err := r.ensureStore(ctx, bucket); err != nil {
		return reason, err
	}
	if reason, err := r.ensureCap(ctx, bucket, values[maxSizeSetting]); err != nil {
		return reason, err
	}
	if waits != nil {
		return "RotationPending", waits
	}
	if len(pending) > 0 {
		return "RolloutPending", errors.New(strings.Join(pending, "; "))
	}
	return "", nil
}

func (r *PlatformReconciler) workloadInput(ctx context.Context, values map[string]string, jwksHash string) (workloadInput, platformv1.Cluster, error) {
	in := workloadInput{Settings: values, Image: r.Image, GateImage: r.GateImage, JWKSHash: jwksHash, JoinCIDR: config.DefaultJoinCIDR}
	var cluster platformv1.Cluster
	if err := r.Client.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); client.IgnoreNotFound(err) != nil {
		return in, cluster, err
	}
	if cluster.Spec.JoinCIDR != "" {
		in.JoinCIDR = cluster.Spec.JoinCIDR
	}
	var nodes corev1.NodeList
	if err := r.Client.List(ctx, &nodes); err != nil {
		return in, cluster, err
	}
	in.HostSources = release.HostSources(nodes.Items)
	return in, cluster, nil
}

// ensureWorkloads applies the workloads and returns what their roll still
// waits for. During a platform upgrade they stay as they are.
func (r *PlatformReconciler) ensureWorkloads(ctx context.Context, values map[string]string, jwksHash string) ([]string, string, error) {
	in, cluster, err := r.workloadInput(ctx, values, jwksHash)
	if err != nil {
		return nil, "", err
	}
	desired, err := renderWorkloads(in)
	if err != nil {
		return nil, "InvalidSettings", err
	}
	if release.Settled(cluster, r.Release) {
		for _, object := range desired {
			// The answer of the API server goes into the object that is applied.
			if err := ssa.Apply(ctx, r.Client, object.DeepCopy(), fieldManager); err != nil {
				reason := "ApplyFailed"
				if meta.IsNoMatchError(err) {
					reason = "MissingCRD"
				}
				return nil, reason, fmt.Errorf("apply %s %s: %w", object.GetKind(), object.GetName(), err)
			}
		}
	}
	var pending []string
	for _, object := range desired {
		if object.GetKind() != "Deployment" {
			continue
		}
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(object.GroupVersionKind())
		err := r.Client.Get(ctx, client.ObjectKeyFromObject(object), live)
		if apierrors.IsNotFound(err) {
			pending = append(pending, "Deployment "+object.GetName()+" does not exist yet")
			continue
		}
		if err != nil {
			return nil, "", err
		}
		if readiness := release.DefaultGate(live); !readiness.Ready {
			pending = append(pending, readiness.Message)
		}
	}
	return pending, "", nil
}

func (r *PlatformReconciler) delete(ctx context.Context, objects []*unstructured.Unstructured) error {
	for _, object := range objects {
		stale := &unstructured.Unstructured{}
		stale.SetGroupVersionKind(object.GroupVersionKind())
		stale.SetNamespace(object.GetNamespace())
		stale.SetName(object.GetName())
		if err := r.Client.Delete(ctx, stale); err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
			return fmt.Errorf("delete %s %s: %w", object.GetKind(), object.GetName(), err)
		}
	}
	return nil
}

// remove deletes the workloads of an add-on that is off.
func (r *PlatformReconciler) remove(ctx context.Context) error {
	var namespace corev1.Namespace
	if err := r.Client.Get(ctx, client.ObjectKey{Name: Namespace}, &namespace); err != nil {
		return client.IgnoreNotFound(err)
	}
	objects, err := templates()
	if err != nil {
		return err
	}
	policy, err := networkPolicy(workloadInput{})
	if err != nil {
		return err
	}
	return r.delete(ctx, append(objects, policy))
}

// ensureRandomSecret makes a Secret with a random value once.
func (r *PlatformReconciler) ensureRandomSecret(ctx context.Context, name, key string) error {
	var live corev1.Secret
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: name}, &live)
	if err == nil && len(live.Data[key]) >= passwordBytes {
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
		ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: name},
		Data:       map[string][]byte{key: []byte(hex.EncodeToString(raw))},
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

var (
	errRotationWaits      = errors.New("the key rotation waits until every registry has loaded the published keys")
	errRotationCollection = errors.New("the key rotation waits until the garbage collection has ended")
)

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
		// A rotation rolls the registries.
		state, err := readCollection(ctx, r.reader())
		if err != nil {
			return nil, err
		}
		if state.Phase != phaseIdle {
			requested, waits = handled, errRotationCollection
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

// bucketCap holds a whole bucket to a Setting with a quota of the object
// store. It stops writes of every kind that stores something, also of a seed
// or of a cached image. It stops no read and no deletion.
type bucketCap struct {
	Client client.Client
	// Admin sets the quota; nil means a new client.
	Admin                  *admin.Client
	Endpoint, User, Bucket string
	// Setting names the size, Key records in the state that a quota is set.
	Setting, Key string
}

func (r *PlatformReconciler) ensureCap(ctx context.Context, bucket, size string) (string, error) {
	quota := bucketCap{Client: r.Client, Admin: r.Admin, Endpoint: r.Endpoint, User: StoreIdentity, Bucket: bucket, Setting: maxSizeSetting, Key: capKey}
	return quota.ensure(ctx, r.reader(), size)
}

func (c bucketCap) ensure(ctx context.Context, reader client.Reader, size string) (string, error) {
	var limit int64
	if size != "" {
		quantity, err := resource.ParseQuantity(size)
		if err != nil || quantity.Sign() <= 0 {
			return "InvalidSettings", fmt.Errorf("setting %s is not a positive quantity", c.Setting)
		}
		limit = quantity.Value()
	}
	var state corev1.ConfigMap
	if err := reader.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: StateConfigMap}, &state); client.IgnoreNotFound(err) != nil {
		return "", err
	}
	// Only a quota that was set is removed: without one no admin user is made.
	if limit == 0 && state.Data[c.Key] == "" {
		return "", nil
	}
	keys, ready, err := objectstorage.EnsureAdminUser(ctx, c.Client)
	if meta.IsNoMatchError(err) {
		return "MissingCRD", err
	}
	if err != nil {
		return "", err
	}
	if !ready {
		return "StorePending", errors.New("the object store has not made the admin user yet")
	}
	gateway := cmp.Or(c.Admin, &admin.Client{})
	var applied any
	if limit > 0 {
		applied = size
		err = gateway.SetBucketQuota(ctx, c.Endpoint, objectstorage.Region, keys, c.User, c.Bucket, limit, 0)
	} else {
		err = gateway.RemoveBucketQuota(ctx, c.Endpoint, objectstorage.Region, keys, c.User, c.Bucket)
	}
	if s3.IsUnavailable(err) {
		return "StorePending", errors.New("the object store does not answer")
	}
	if err != nil {
		return "CapFailed", fmt.Errorf("set the quota of the bucket: %w", err)
	}
	return "", mergeState(ctx, c.Client, map[string]any{c.Key: applied})
}

// An upload older than this is left: the registry purges its session at the
// same age.
const uploadLifetime = 24 * time.Hour

// abortUploads removes the parts of the uploads that nobody finished. The data
// of an unfinished upload is a multipart upload, which the purge of the
// registry does not abort.
func (r *PlatformReconciler) abortUploads(ctx context.Context) error {
	store, found, err := hostedStore(ctx, r.Client, r.S3, r.Endpoint)
	if err != nil || !found {
		return err
	}
	return abortStaleUploads(ctx, r.S3, r.Endpoint, storeBucket{Name: store.Name, Credentials: store.Credentials}, inventory.Root, r.Now)
}

func abortStaleUploads(ctx context.Context, c *s3.Client, endpoint string, store storeBucket, prefix string, now func() time.Time) error {
	uploads, err := c.ListUploads(ctx, endpoint, objectstorage.Region, store.Credentials, store.Name, prefix)
	if err != nil {
		return err
	}
	if now == nil {
		now = time.Now
	}
	for _, upload := range uploads {
		// A store that gives no time gives no age.
		if upload.Initiated.IsZero() || now().Sub(upload.Initiated) < uploadLifetime {
			continue
		}
		if err := c.AbortUpload(ctx, endpoint, objectstorage.Region, store.Credentials, store.Name, upload); err != nil {
			return err
		}
	}
	return nil
}

func watchedSetting(obj client.Object) bool {
	return strings.HasPrefix(obj.GetName(), "registry.")
}

func (r *PlatformReconciler) SetupWithManager(mgr ctrl.Manager) error {
	toAddon := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: addons.Registry}}}
	})
	named := predicate.NewPredicateFuncs(func(obj client.Object) bool { return obj.GetName() == addons.Registry })
	return ctrl.NewControllerManagedBy(mgr).Named("registry-platform").
		For(&platformv1.Addon{}, builder.WithPredicates(named, predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}))).
		Watches(&platformv1.Setting{}, toAddon, builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
			// The TLS mode chooses the issuer of the certificates.
			return watchedSetting(obj) || obj.GetName() == tlsModeSetting
		}))).
		// A changed field is applied over, and a roll is seen at once.
		Watches(&appsv1.Deployment{}, toAddon, builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool { return obj.GetNamespace() == Namespace }))).
		Watches(&corev1.Node{}, toAddon, builder.WithPredicates(release.NodeAddressesChanged())).
		// An upgrade that ends lets the workloads change.
		Watches(&platformv1.Cluster{}, toAddon, builder.WithPredicates(releaseChanged())).
		Complete(r)
}

// releaseChanged passes a Cluster whose release starts or ends to be applied.
func releaseChanged() predicate.Funcs {
	return predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		before, okBefore := e.ObjectOld.(*platformv1.Cluster)
		after, okAfter := e.ObjectNew.(*platformv1.Cluster)
		return okBefore && okAfter && (before.Status.Version != after.Status.Version || before.ReleaseBeingApplied() != after.ReleaseBeingApplied())
	}}
}

// componentImage is the Distribution image that the release carries.
func componentImage(bundle release.Bundle) string {
	for _, component := range bundle.Spec.Components {
		if component.Name == addons.Registry {
			return component.Image
		}
	}
	return ""
}

// SetupWithManager adds the controllers of the registry.
func SetupWithManager(mgr ctrl.Manager, bundle release.Bundle) error {
	exclusive := &sync.RWMutex{}
	mirrors := &MirrorReconciler{
		Client: mgr.GetClient(), S3: &s3.Client{}, Endpoint: objectstorage.Endpoint,
		Release: bundle.Spec.Version, Image: componentImage(bundle),
	}
	if err := mirrors.SetupWithManager(mgr); err != nil {
		return err
	}
	registries := &RegistryReconciler{Client: mgr.GetClient(), State: mgr.GetAPIReader(), Exclusive: exclusive, S3: &s3.Client{}, Endpoint: objectstorage.Endpoint}
	runtime := &PlatformReconciler{
		State: mgr.GetAPIReader(), Exclusive: exclusive, Collected: registries.scanner.Prune,
		Client: mgr.GetClient(), S3: &s3.Client{}, Endpoint: objectstorage.Endpoint,
		Release: bundle.Spec.Version, Image: componentImage(bundle), GateImage: bundle.Spec.Image,
	}
	if err := runtime.SetupWithManager(mgr); err != nil {
		return err
	}
	if err := registries.SetupWithManager(mgr); err != nil {
		return err
	}
	return (&CredentialReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr)
}
