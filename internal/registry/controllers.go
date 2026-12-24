package registry

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory"
	"github.com/cloudyfolks-io/bedrock/internal/registry/token"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const (
	reasonReady           = "Ready"
	reasonNotAvailable    = "RegistryNotAvailable"
	reasonRegistryMissing = "RegistryNotFound"
	reasonRegistryPending = "RegistryNotReady"
	reasonSecretNameTaken = "SecretNameTaken"

	reasonNamespaceReserved = "NamespaceReserved"
	reasonPathNotEmpty      = "PathNotEmpty"
	reasonStorePending      = "StorePending"
	reasonPathTooLong       = "PathTooLong"
	reasonScanFailed        = "ScanFailed"
	reasonNotEmpty          = "NotEmpty"
	reasonDeleting          = "Deleting"
	reasonCollecting        = "GarbageCollection"
	credentialRequeue       = 10 * time.Minute
	// A scan holds one of the few workers, and a path can hold any number of
	// tags. What a scan has read is kept, so the next one goes further.
	scanDeadline = 30 * time.Second
	// A scan or a deletion that waits for something is tried again.
	retryRequeue = time.Minute

	// The status lists this many repositories, and this many tags of each.
	listedRepositories = 50
	listedTags         = 10

	// A token of a deleted Registry writes until it has expired. The margin
	// covers a gate that has not seen the deletion yet and clocks that differ.
	tokenDrain = token.Expiry + 30*time.Second

	// A repository name holds at most 255 characters, the path included.
	maxPathLength = 200
)

// RegistryReconciler gives a Registry its repository namespace,
// <namespace>/<name>, shows what it holds, and removes that with the
// Registry. It writes nothing to Distribution: the namespace exists as soon as
// a token names it.
type RegistryReconciler struct {
	Client   client.Client
	S3       *s3.Client
	Endpoint string
	Now      func() time.Time
	// ScanTimeout ends a scan; zero means thirty seconds.
	ScanTimeout time.Duration
	// State reads where the garbage collection is, without a cache; nil means
	// Client.
	State client.Reader
	// Exclusive keeps the collector from starting while a purge or a cleanup
	// by retention runs.
	Exclusive *sync.RWMutex
	// Gate is the address of the gate, which retention removes through; empty
	// means its Service.
	Gate string

	scanner inventory.Scanner
}

func (r *RegistryReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *RegistryReconciler) store(ctx context.Context) (inventory.Bucket, bool, error) {
	return hostedStore(ctx, r.Client, r.S3, r.Endpoint)
}

// hostedStore is the bucket of the registry. It is not found while the keys do
// not exist.
func hostedStore(ctx context.Context, c client.Reader, objects *s3.Client, endpoint string) (inventory.Bucket, bool, error) {
	values, err := settings.Effective(ctx, c)
	if err != nil {
		return inventory.Bucket{}, false, err
	}
	var identity corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: StoreIdentity}, &identity); err != nil {
		return inventory.Bucket{}, false, client.IgnoreNotFound(err)
	}
	return bucketWith(identity, objects, endpoint, values[bucketSetting]), true, nil
}

func (r *RegistryReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var registry registryv1.Registry
	if err := r.Client.Get(ctx, req.NamespacedName, &registry); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !registry.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &registry)
	}
	// The finalizer comes before the path, so no path goes without a purge.
	if controllerutil.AddFinalizer(&registry, finalizer) {
		if err := r.Client.Update(ctx, &registry); err != nil {
			return ctrl.Result{}, err
		}
	}
	host, _, ok, err := available(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	// A path that is set stays: what the bucket holds under it is its own.
	// What was read before stays until it can be read again.
	status := registry.Status.DeepCopy()
	path := status.Path
	requeue := steadyRequeue
	ready := metav1.Condition{Type: commonv1.ConditionReady, Status: metav1.ConditionTrue, Reason: reasonReady, ObservedGeneration: registry.Generation}
	switch {
	case registry.Namespace == SeedNamespace || registry.Namespace == mirrorsNamespace:
		ready.Status, ready.Reason, ready.Message = metav1.ConditionFalse, reasonNamespaceReserved, "the registry paths under "+registry.Namespace+"/ are reserved"
	case !ok:
		ready.Status, ready.Reason, ready.Message = metav1.ConditionFalse, reasonNotAvailable, "the addon registry is off or the Setting "+hostSetting+" is empty"
	case path == "" && len(registry.Namespace+"/"+registry.Name) > maxPathLength:
		ready.Status, ready.Reason = metav1.ConditionFalse, reasonPathTooLong
		ready.Message = fmt.Sprintf("the namespace and the name together hold more than %d characters; make a Registry with a shorter name", maxPathLength-1)
	case path == "":
		want := registry.Namespace + "/" + registry.Name
		reason, message, err := r.claim(ctx, want)
		if err != nil {
			return ctrl.Result{}, err
		}
		if reason == "" {
			path = want
		} else {
			ready.Status, ready.Reason, ready.Message = metav1.ConditionFalse, reason, message
			requeue = pendingRequeue
		}
	}
	status.Path, status.Host = path, ""
	if ok {
		status.Host = host
	}
	var retention, webhook *metav1.Condition
	if ready.Status == metav1.ConditionTrue {
		ready.Message = "push to " + host + "/" + path + "/<repository>"
		// Before the cleanup, whose deletions are sent: an error here would also
		// lose the record of what it removed.
		if webhook, err = r.webhook(ctx, &registry); err != nil {
			return ctrl.Result{}, err
		}
		if webhook != nil && webhook.Status != metav1.ConditionTrue {
			requeue = min(requeue, retryRequeue)
		}
		// Before the scan, so the numbers are those of what is left.
		var again time.Duration
		if retention, again = r.retain(ctx, &registry, status); again > 0 {
			requeue = min(requeue, again)
		}
		if err := r.scan(ctx, &registry, status); err != nil {
			logf.FromContext(ctx).Error(err, "read the images of the registry")
			ready.Status, ready.Reason, ready.Message = metav1.ConditionFalse, reasonScanFailed, "the images cannot be read now; the numbers are those of the last scan"
			requeue = min(requeue, retryRequeue)
		}
	} else {
		// A header that the tenant withdraws meanwhile must not stay.
		if err := r.dropWebhookSecret(ctx, registry.UID); err != nil {
			return ctrl.Result{}, err
		}
		if registry.Spec.Retention != nil {
			retention = &metav1.Condition{Type: ConditionRetentionReady, Status: metav1.ConditionFalse, Reason: ready.Reason,
				Message: "nothing is removed while the registry is not ready", ObservedGeneration: registry.Generation}
		}
		if registry.Spec.Webhook != nil {
			webhook = &metav1.Condition{Type: ConditionWebhookReady, Status: metav1.ConditionFalse, Reason: ready.Reason,
				Message: "no event is sent while the registry is not ready", ObservedGeneration: registry.Generation}
		}
	}
	status.HardBytes = -1
	if limit, ok := ownLimit(&registry); ok {
		status.HardBytes = limit
	}
	shown := registry.DeepCopy()
	shown.Status = *status
	held, err := allowanceOf(ctx, r.Client, shown)
	if err != nil {
		return ctrl.Result{}, err
	}
	commonv1.SetCondition(&status.Conditions, ready)
	commonv1.SetCondition(&status.Conditions, held.condition(registry.Generation))
	if retention == nil {
		meta.RemoveStatusCondition(&status.Conditions, ConditionRetentionReady)
	} else {
		commonv1.SetCondition(&status.Conditions, *retention)
	}
	if webhook == nil {
		meta.RemoveStatusCondition(&status.Conditions, ConditionWebhookReady)
	} else {
		commonv1.SetCondition(&status.Conditions, *webhook)
	}
	status.ObservedGeneration = registry.Generation
	if err := r.applyRecorded(ctx, &registry, *status); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// apply writes the whole status: a field that is left out is removed.
func (r *RegistryReconciler) apply(ctx context.Context, registry *registryv1.Registry, status registryv1.RegistryStatus) error {
	return ssa.ApplyStatus(ctx, r.Client, &registryv1.Registry{
		TypeMeta: metav1.TypeMeta{APIVersion: registryv1.GroupVersion.String(), Kind: "Registry"},
		// The version makes a pass on an old copy fail: it would remove a path
		// that was set since, and the path could not be claimed again.
		ObjectMeta: metav1.ObjectMeta{Namespace: registry.Namespace, Name: registry.Name, ResourceVersion: registry.ResourceVersion},
		Status:     status,
	}, fieldManager)
}

// applyRecorded is apply, but it does not lose the record of what a cleanup
// removed to a change of the Registry that was made meanwhile.
func (r *RegistryReconciler) applyRecorded(ctx context.Context, registry *registryv1.Registry, status registryv1.RegistryStatus) error {
	err := r.apply(ctx, registry, status)
	if !apierrors.IsConflict(err) || equality.Semantic.DeepEqual(status.LastRetention, registry.Status.LastRetention) {
		return err
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var live registryv1.Registry
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(registry), &live); err != nil {
			return client.IgnoreNotFound(err)
		}
		if live.UID != registry.UID || live.Status.Path != "" && live.Status.Path != status.Path {
			return nil
		}
		return r.apply(ctx, &live, status)
	})
}

// scan reads what the path of the Registry holds into the status.
func (r *RegistryReconciler) scan(ctx context.Context, registry *registryv1.Registry, status *registryv1.RegistryStatus) error {
	owned := registry.DeepCopy()
	owned.Status.Path = status.Path
	tree, ok := treeOf(owned)
	if !ok {
		return nil
	}
	bucket, found, err := r.store(ctx)
	if err != nil {
		return err
	}
	if !found {
		return errors.New("the object store identity is not ready")
	}
	state, err := readCollection(ctx, cmp.Or[client.Reader](r.State, r.Client))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(r.ScanTimeout, scanDeadline))
	defer cancel()
	held, err := r.scanner.Scan(ctx, bucket, tree, state.Collected)
	if err != nil {
		return err
	}
	var tags, untagged int64
	var listed []registryv1.RegistryRepository
	for _, repository := range held.Repositories {
		tags += int64(len(repository.Tags))
		untagged += int64(len(repository.Untagged))
		if len(listed) < listedRepositories {
			listed = append(listed, listRepository(repository))
		}
	}
	used, repositories := held.UsedBytes(), int64(len(held.Repositories))
	status.UsedBytes, status.RepositoryCount, status.TagCount, status.UntaggedCount = &used, &repositories, &tags, &untagged
	status.Repositories, status.Truncated = listed, len(held.Repositories) > listedRepositories
	status.LastScanTime = &metav1.Time{Time: r.now().Truncate(time.Second)}
	return nil
}

func listRepository(repository inventory.Repository) registryv1.RegistryRepository {
	newest := slices.Clone(repository.Tags)
	slices.SortFunc(newest, func(a, b inventory.Tag) int {
		return cmp.Or(b.PushedAt.Compare(a.PushedAt), cmp.Compare(a.Name, b.Name))
	})
	listed := registryv1.RegistryRepository{Name: repository.Name, TagCount: int64(len(newest))}
	for _, tag := range newest[:min(len(newest), listedTags)] {
		listed.Tags = append(listed.Tags, registryv1.RegistryTag{Name: tag.Name, Digest: tag.Digest, PushedAt: metav1.Time{Time: tag.PushedAt.Truncate(time.Second)}, SizeBytes: tag.SizeBytes})
	}
	return listed
}

// treeOf is the part of the bucket that belongs to the Registry and to nothing
// else. Both names are one whole path component, so the prefix is never that of
// all repositories or of a namespace, and no tree holds another. A Registry
// without its path owns nothing: what is under its name is of an earlier one.
func treeOf(registry *registryv1.Registry) (string, bool) {
	namespace, name := registry.Namespace, registry.Name
	if !component.MatchString(namespace) || !component.MatchString(name) || namespace == SeedNamespace || namespace == mirrorsNamespace ||
		registry.Status.Path != namespace+"/"+name {
		return "", false
	}
	return repositoriesPrefix + registry.Status.Path + "/", true
}

var component = regexp.MustCompile(`^` + token.PathComponent + `$`)

// wait says why the images of a deleted Registry are still there.
type wait struct {
	reason, message string
	after           time.Duration
}

// purge removes the repositories of a deleted Registry. Their blobs stay: a
// blob can be of other repositories too, and garbage collection frees it.
// Only the keys of the bucket are needed, so it works while the add-on is off.
func (r *RegistryReconciler) purge(ctx context.Context, registry *registryv1.Registry) (wait, error) {
	tree, ok := treeOf(registry)
	if !ok {
		return wait{}, nil
	}
	bucket, found, err := r.store(ctx)
	if err != nil || !found {
		return wait{}, err
	}
	unavailable := func(err error) (wait, error) {
		if s3.IsCode(err, s3.NoSuchBucket) {
			return wait{}, nil
		}
		logf.FromContext(ctx).Error(err, "delete the images of the registry")
		return wait{reasonStorePending, "the object store does not delete the images yet", pendingRequeue}, nil
	}
	force := registry.Spec.ForceDestroy
	if !force {
		if force, err = r.namespaceLeaving(ctx, registry.Namespace); err != nil {
			return wait{}, err
		}
	}
	if !force {
		holds, err := bucket.HoldsImages(ctx, tree)
		if err != nil {
			return unavailable(err)
		}
		if holds {
			return wait{reasonNotEmpty, "the registry holds images; set forceDestroy to delete it with its images", retryRequeue}, nil
		}
	}
	if left := registry.DeletionTimestamp.Add(tokenDrain).Sub(r.now()); left > 0 {
		return wait{reasonDeleting, "the images are deleted when the tokens of the registry have expired", left}, nil
	}
	// The collector reads the repositories that this removes.
	if r.Exclusive != nil {
		r.Exclusive.RLock()
		defer r.Exclusive.RUnlock()
	}
	state, err := readCollection(ctx, cmp.Or[client.Reader](r.State, r.Client))
	if err != nil {
		return wait{}, err
	}
	if state.Phase != phaseIdle {
		return wait{reasonCollecting, "the images are deleted when the garbage collection has ended", pendingRequeue}, nil
	}
	if err := r.S3.DeletePrefix(ctx, r.Endpoint, objectstorage.Region, bucket.Credentials, bucket.Name, tree); err != nil {
		return unavailable(err)
	}
	r.scanner.Forget(tree)
	return wait{}, nil
}

func (r *RegistryReconciler) namespaceLeaving(ctx context.Context, name string) (bool, error) {
	var stored corev1.Namespace
	if err := r.Client.Get(ctx, client.ObjectKey{Name: name}, &stored); err != nil {
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	}
	return !stored.DeletionTimestamp.IsZero(), nil
}

func (r *RegistryReconciler) finalize(ctx context.Context, registry *registryv1.Registry) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(registry, finalizer) {
		return ctrl.Result{}, nil
	}
	pending, err := r.purge(ctx, registry)
	if err != nil {
		return ctrl.Result{}, err
	}
	if pending.reason != "" {
		status := registry.Status.DeepCopy()
		commonv1.SetCondition(&status.Conditions, metav1.Condition{Type: commonv1.ConditionReady, Status: metav1.ConditionFalse,
			Reason: pending.reason, Message: pending.message, ObservedGeneration: registry.Generation})
		status.ObservedGeneration = registry.Generation
		return ctrl.Result{RequeueAfter: pending.after}, r.apply(ctx, registry, *status)
	}
	if err := forgetChange(ctx, r.Client, registry.UID); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.dropWebhookSecret(ctx, registry.UID); err != nil {
		return ctrl.Result{}, err
	}
	controllerutil.RemoveFinalizer(registry, finalizer)
	return ctrl.Result{}, client.IgnoreNotFound(r.Client.Update(ctx, registry))
}

// claim returns why a path is not free. It is free when the bucket holds
// nothing under it: what is there was pushed to an earlier Registry of this
// name, perhaps of another owner.
func (r *RegistryReconciler) claim(ctx context.Context, path string) (string, string, error) {
	bucket, found, err := r.store(ctx)
	if err != nil {
		return "", "", err
	}
	if !found {
		return reasonStorePending, "the object store identity is not ready", nil
	}
	page, err := r.S3.ListObjectsV2(ctx, r.Endpoint, objectstorage.Region, bucket.Credentials, bucket.Name, repositoriesPrefix+path+"/", "")
	if s3.IsUnavailable(err) || s3.IsCode(err, "NoSuchBucket") {
		return reasonStorePending, "the bucket of the registry does not answer yet", nil
	}
	if err != nil {
		return "", "", err
	}
	if len(page.Objects) > 0 {
		return reasonPathNotEmpty, "the bucket holds images of an earlier Registry under " + path + "; an administrator must delete them", nil
	}
	return "", "", nil
}

// every maps a change of the add-on or of its Settings to all objects of a kind.
func every(c client.Client, list client.ObjectList) handler.MapFunc {
	return func(ctx context.Context, _ client.Object) []reconcile.Request {
		items := list.DeepCopyObject().(client.ObjectList)
		if err := c.List(ctx, items); err != nil {
			return nil
		}
		var requests []reconcile.Request
		_ = meta.EachListItem(items, func(obj runtime.Object) error {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(obj.(client.Object))})
			return nil
		})
		return requests
	}
}

// registriesOfProject queues the Registries whose limit a Project sets.
func (r *RegistryReconciler) registriesOfProject(ctx context.Context, obj client.Object) []reconcile.Request {
	project, ok := obj.(*iamv1.Project)
	if !ok {
		return nil
	}
	var registries registryv1.RegistryList
	if err := r.Client.List(ctx, &registries, client.InNamespace(iamv1.ProjectNamespace(project.Spec.TenantRef, project.Name))); err != nil {
		logf.FromContext(ctx).Error(err, "list the registries of a project")
		return nil
	}
	var requests []reconcile.Request
	for i := range registries.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&registries.Items[i])})
	}
	return requests
}

// siblingsOf queues the other Registries of a project whose limit they share:
// what one stores decides whether the others are full.
func (r *RegistryReconciler) siblingsOf(ctx context.Context, obj client.Object) []reconcile.Request {
	var projects iamv1.ProjectList
	if err := r.Client.List(ctx, &projects); err != nil {
		logf.FromContext(ctx).Error(err, "list the projects")
		return nil
	}
	limited := slices.ContainsFunc(projects.Items, func(project iamv1.Project) bool {
		return iamv1.ProjectNamespace(project.Spec.TenantRef, project.Name) == obj.GetNamespace() && project.Spec.Quota.RegistryStorage != nil
	})
	if !limited {
		return nil
	}
	var registries registryv1.RegistryList
	if err := r.Client.List(ctx, &registries, client.InNamespace(obj.GetNamespace())); err != nil {
		logf.FromContext(ctx).Error(err, "list the registries of a project")
		return nil
	}
	var requests []reconcile.Request
	for i := range registries.Items {
		if registries.Items[i].Name != obj.GetName() {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&registries.Items[i])})
		}
	}
	return requests
}

// usageChanged lets the changes of what a Registry stores pass, its end too.
var usageChanged = predicate.Funcs{
	CreateFunc:  func(event.CreateEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
	UpdateFunc: func(e event.UpdateEvent) bool {
		before, okBefore := e.ObjectOld.(*registryv1.Registry)
		after, okAfter := e.ObjectNew.(*registryv1.Registry)
		return okBefore && okAfter && storedBy(before) != storedBy(after)
	},
}

func watchPlatform(build *builder.Builder, c client.Client, list client.ObjectList) *builder.Builder {
	named := predicate.NewPredicateFuncs(func(obj client.Object) bool { return obj.GetName() == addons.Registry })
	return build.
		Watches(&platformv1.Addon{}, handler.EnqueueRequestsFromMapFunc(every(c, list)), builder.WithPredicates(named, predicate.GenerationChangedPredicate{})).
		Watches(&platformv1.Setting{}, handler.EnqueueRequestsFromMapFunc(every(c, list)), builder.WithPredicates(predicate.NewPredicateFuncs(watchedSetting)))
}

// The gate marks every write, so one push of many layers is many marks.
const markSettle = 5 * time.Second

// written queues the Registries whose mark the gate moved.
func (r *RegistryReconciler) written() handler.Funcs {
	return handler.Funcs{UpdateFunc: func(ctx context.Context, e event.UpdateEvent, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		before, okBefore := e.ObjectOld.(*corev1.ConfigMap)
		after, okAfter := e.ObjectNew.(*corev1.ConfigMap)
		if !okBefore || !okAfter {
			return
		}
		marked := map[string]bool{}
		for uid, mark := range after.Data {
			if before.Data[uid] != mark {
				marked[uid] = true
			}
		}
		// A collection frees storage of the registries that lost images.
		collected := collectedAt(before) != collectedAt(after)
		if len(marked) == 0 && !collected {
			return
		}
		// Every stored blob is a mark, and a status is large: nothing here is
		// written to, so no copy is needed.
		var registries registryv1.RegistryList
		if err := r.Client.List(ctx, &registries, client.UnsafeDisableDeepCopy); err != nil {
			logf.FromContext(ctx).Error(err, "list the registries that were written")
			return
		}
		for i := range registries.Items {
			if registry := &registries.Items[i]; collected || marked[string(registry.UID)] {
				queue.AddAfter(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(registry)}, markSettle)
			}
		}
	}}
}

func collectedAt(state *corev1.ConfigMap) time.Time {
	var held collection
	_ = json.Unmarshal([]byte(state.Data[collectionKey]), &held)
	return held.Collected
}

func (r *RegistryReconciler) SetupWithManager(mgr ctrl.Manager) error {
	state := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetNamespace() == Namespace && obj.GetName() == StateConfigMap
	})
	build := ctrl.NewControllerManagedBy(mgr).Named("registry").
		// Each scan writes the status, which must not start the next one.
		For(&registryv1.Registry{}, builder.WithPredicates(predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}))).
		Watches(&corev1.ConfigMap{}, r.written(), builder.WithPredicates(state)).
		Watches(&registryv1.Registry{}, handler.EnqueueRequestsFromMapFunc(r.siblingsOf), builder.WithPredicates(usageChanged)).
		Watches(&iamv1.Project{}, handler.EnqueueRequestsFromMapFunc(r.registriesOfProject), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		// The ceiling of a tenant is split over its projects.
		Watches(&iamv1.Tenant{}, handler.EnqueueRequestsFromMapFunc(every(r.Client, &registryv1.RegistryList{})), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		// A slow scan or deletion must not hold up the others.
		WithOptions(controller.Options{MaxConcurrentReconciles: 4})
	return watchPlatform(build, r.Client, &registryv1.RegistryList{}).Complete(r)
}

// CredentialReconciler turns a RegistryCredential into a robot login. The
// password lives only in the Secret of the Project. The registry namespace
// keeps a SHA-256 digest of it, which the token service compares.
type CredentialReconciler struct {
	Client client.Client
	Random io.Reader
}

func SecretName(credential *registryv1.RegistryCredential) string {
	return credential.Name + "-docker"
}

func verifierOf(password []byte) []byte {
	sum := sha256.Sum256(password)
	return sum[:]
}

func dockerConfig(username, password string, hosts ...string) ([]byte, error) {
	auths := map[string]map[string]string{}
	for _, host := range hosts {
		if host == "" {
			continue
		}
		auths[host] = map[string]string{
			"username": username, "password": password,
			"auth": base64.StdEncoding.EncodeToString([]byte(username + ":" + password)),
		}
	}
	return json.Marshal(map[string]any{"auths": auths})
}

func (r *CredentialReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var credential registryv1.RegistryCredential
	if err := r.Client.Get(ctx, req.NamespacedName, &credential); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	verifier := client.ObjectKey{Namespace: Namespace, Name: verifierName(string(credential.UID))}
	if !credential.DeletionTimestamp.IsZero() {
		// Revoke before the object goes: the token service reads the digest.
		stale := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: verifier.Namespace, Name: verifier.Name}}
		if err := client.IgnoreNotFound(r.Client.Delete(ctx, stale)); err != nil {
			return ctrl.Result{}, err
		}
		if controllerutil.RemoveFinalizer(&credential, finalizer) {
			return ctrl.Result{}, r.Client.Update(ctx, &credential)
		}
		return ctrl.Result{}, nil
	}
	if controllerutil.AddFinalizer(&credential, finalizer) {
		if err := r.Client.Update(ctx, &credential); err != nil {
			return ctrl.Result{}, err
		}
	}

	username := RobotUsername(credential.Namespace, credential.Name)
	reason, message, err := r.converge(ctx, &credential, verifier, username)
	if err != nil {
		return ctrl.Result{}, err
	}
	ready := metav1.Condition{Type: commonv1.ConditionReady, Status: metav1.ConditionTrue, Reason: reasonReady, Message: message, ObservedGeneration: credential.Generation}
	if reason != reasonReady {
		ready.Status, ready.Reason = metav1.ConditionFalse, reason
	}
	conditions := []metav1.Condition{}
	commonv1.SetCondition(&conditions, ready)
	status := &registryv1.RegistryCredential{
		TypeMeta:   metav1.TypeMeta{APIVersion: registryv1.GroupVersion.String(), Kind: "RegistryCredential"},
		ObjectMeta: metav1.ObjectMeta{Namespace: credential.Namespace, Name: credential.Name},
		Status: registryv1.RegistryCredentialStatus{
			CommonStatus: commonv1.CommonStatus{ObservedGeneration: credential.Generation, Conditions: conditions},
			Username:     username,
		},
	}
	if reason == reasonReady {
		status.Status.SecretName = SecretName(&credential)
		status.Status.SecretReset = credential.Annotations[AnnotationReset]
	}
	if err := ssa.ApplyStatus(ctx, r.Client, status, fieldManager); err != nil {
		return ctrl.Result{}, err
	}
	requeue := credentialRequeue
	if reason == reasonRegistryPending {
		requeue = pendingRequeue
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

func (r *CredentialReconciler) converge(ctx context.Context, credential *registryv1.RegistryCredential, verifier client.ObjectKey, username string) (string, string, error) {
	var registry registryv1.Registry
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: credential.Namespace, Name: credential.Spec.RegistryRef.Name}, &registry)
	if apierrors.IsNotFound(err) {
		return reasonRegistryMissing, "the Registry " + credential.Spec.RegistryRef.Name + " does not exist", nil
	}
	if err != nil {
		return "", "", err
	}
	host, cacheHost, ok, err := available(ctx, r.Client)
	if err != nil {
		return "", "", err
	}
	if !ok {
		return reasonNotAvailable, "the addon registry is off or the Setting " + hostSetting + " is empty", nil
	}
	if ownedPath(&registry) == "" {
		return reasonRegistryPending, "the Registry " + registry.Name + " has no path; see its Ready condition", nil
	}

	var tenant corev1.Secret
	err = r.Client.Get(ctx, client.ObjectKey{Namespace: credential.Namespace, Name: SecretName(credential)}, &tenant)
	exists := err == nil
	if err != nil && !apierrors.IsNotFound(err) {
		return "", "", err
	}
	if exists && !metav1.IsControlledBy(&tenant, credential) {
		return reasonSecretNameTaken, "the Secret " + tenant.Name + " exists and this credential does not own it", nil
	}
	var stored corev1.Secret
	if err := r.Client.Get(ctx, verifier, &stored); err != nil && !apierrors.IsNotFound(err) {
		return "", "", err
	}
	password := tenant.Data["password"]
	desired, err := dockerConfig(username, string(password), host, cacheHost)
	if err != nil {
		return "", "", err
	}
	// The digest decides. A password that the Project wrote itself, a lost
	// digest or a reset request each give a new random password.
	current := exists && len(password) > 0 && tenant.Type == corev1.SecretTypeDockerConfigJson &&
		subtle.ConstantTimeCompare(verifierOf(password), stored.Data[verifierKey]) == 1 &&
		credential.Annotations[AnnotationReset] == credential.Status.SecretReset
	if current && string(tenant.Data[dockerConfigKey]) == string(desired) && string(tenant.Data["host"]) == host {
		return reasonReady, "the Secret " + tenant.Name + " holds the login", nil
	}
	if !current {
		raw := make([]byte, passwordBytes)
		random := r.Random
		if random == nil {
			random = rand.Reader
		}
		if _, err := io.ReadFull(random, raw); err != nil {
			return "", "", err
		}
		password = []byte(base64.RawURLEncoding.EncodeToString(raw))
		if desired, err = dockerConfig(username, string(password), host, cacheHost); err != nil {
			return "", "", err
		}
		digest := &corev1.Secret{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
			ObjectMeta: metav1.ObjectMeta{Namespace: verifier.Namespace, Name: verifier.Name, Labels: map[string]string{
				credentialLabel: "true",
			}, Annotations: map[string]string{credentialLabel: credential.Namespace + "/" + credential.Name}},
			Data: map[string][]byte{verifierKey: verifierOf(password)},
		}
		if err := ssa.Apply(ctx, r.Client, digest, fieldManager); err != nil {
			return "", "", err
		}
	}
	if exists && tenant.Type != corev1.SecretTypeDockerConfigJson {
		// The type of a Secret cannot change.
		if err := client.IgnoreNotFound(r.Client.Delete(ctx, &tenant)); err != nil {
			return "", "", err
		}
	}
	login := &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: credential.Namespace, Name: SecretName(credential),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(credential, registryv1.GroupVersion.WithKind("RegistryCredential"))},
		},
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{dockerConfigKey: desired, "host": []byte(host), "username": []byte(username), "password": password},
	}
	if err := ssa.Apply(ctx, r.Client, login, fieldManager); err != nil {
		return "", "", err
	}
	return reasonReady, "the Secret " + login.Name + " holds the login", nil
}

func (r *CredentialReconciler) SetupWithManager(mgr ctrl.Manager) error {
	build := ctrl.NewControllerManagedBy(mgr).Named("registry-credential").For(&registryv1.RegistryCredential{})
	return watchPlatform(build, r.Client, &registryv1.RegistryCredentialList{}).Complete(r)
}
