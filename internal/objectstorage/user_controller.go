package objectstorage

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
	"github.com/cloudyfolks-io/bedrock/internal/platform"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const legacyUserMessage = "this user was made by an older release; delete the BucketUser and create it again"

var userFinalizer = platform.Finalizer("BucketUser")

type UserReconciler struct {
	Client   client.Client
	S3       *s3.Client
	Endpoint string
	Rules    func(context.Context) (Rules, error)
}

type userState struct {
	outcome
	secret string
	arn    string
	// suspended is true when the project of a ready user is suspended.
	suspended bool
}

func (r *UserReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var user storagev1.BucketUser
	if err := r.Client.Get(ctx, req.NamespacedName, &user); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !user.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &user)
	}
	if err := r.ensureFinalizer(ctx, &user); err != nil {
		return ctrl.Result{}, err
	}
	suspended, err := r.projectSuspended(ctx, user.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	effective := user.DeepCopy()
	if suspended {
		effective.Spec.Suspended = true
		// The block comes before every gate of the render.
		if err := r.block(ctx, effective); err != nil {
			return r.report(ctx, &user, userBlocked(reasonBlockFailed, "the keys of the suspended project cannot be blocked: "+err.Error(), pendingRequeue)), nil
		}
	}
	state, err := r.converge(ctx, effective)
	if err != nil {
		return ctrl.Result{}, err
	}
	if suspended && state.ready() {
		state.message, state.suspended = "the project is suspended", true
	}
	return r.report(ctx, &user, state), nil
}

func (r *UserReconciler) projectSuspended(ctx context.Context, namespace string) (bool, error) {
	var ns corev1.Namespace
	if err := r.Client.Get(ctx, client.ObjectKey{Name: namespace}, &ns); err != nil {
		return false, err
	}
	return commonv1.Suspended(&ns), nil
}

// block empties the operation mask of the RGW user that the BucketUser owns.
func (r *UserReconciler) block(ctx context.Context, user *storagev1.BucketUser) error {
	rook, found, err := getRook(ctx, r.Client, cephObjectStoreUserGVK, client.ObjectKey{Namespace: StoreNamespace, Name: rgwUserOf(user)})
	if err != nil || !found || !ownsRookUser(rook, user) {
		return err
	}
	patch := []byte(`{"spec":{"opMask":[]}}`)
	return r.Client.Patch(ctx, rook, client.RawPatch(types.MergePatchType, patch), client.FieldOwner(storagev1.ObjectStorageFieldManager))
}

func (r *UserReconciler) ensureFinalizer(ctx context.Context, user *storagev1.BucketUser) error {
	if controllerutil.ContainsFinalizer(user, userFinalizer) {
		return nil
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &storagev1.BucketUser{}
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(user), latest); err != nil {
			return err
		}
		controllerutil.AddFinalizer(latest, userFinalizer)
		if err := r.Client.Update(ctx, latest, client.FieldOwner(storagev1.ObjectStorageFieldManager)); err != nil {
			return err
		}
		*user = *latest
		return nil
	})
}

func (r *UserReconciler) finalize(ctx context.Context, user *storagev1.BucketUser) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(user, userFinalizer) {
		// A finalizer of a user keeps the object. Without the one of Bedrock
		// before the deletion, the RGW user and its keys are still there.
		suspended, err := r.projectSuspended(ctx, user.Namespace)
		if err != nil || !suspended {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		return ctrl.Result{}, r.block(ctx, user)
	}
	if err := r.release(ctx, user); err != nil {
		return ctrl.Result{}, err
	}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &storagev1.BucketUser{}
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(user), latest); err != nil {
			return client.IgnoreNotFound(err)
		}
		controllerutil.RemoveFinalizer(latest, userFinalizer)
		return client.IgnoreNotFound(r.Client.Update(ctx, latest, client.FieldOwner(storagev1.ObjectStorageFieldManager)))
	})
	return ctrl.Result{}, err
}

func (r *UserReconciler) release(ctx context.Context, user *storagev1.BucketUser) error {
	rgwName := rgwUserOf(user)
	rook, found, err := getRook(ctx, r.Client, cephObjectStoreUserGVK, client.ObjectKey{Namespace: StoreNamespace, Name: rgwName})
	if err != nil {
		return err
	}
	if found && hasAccountRef(rook) && ownsRookUser(rook, user) {
		r.dropPolicy(ctx, user.Namespace, rgwName)
		if err := client.IgnoreNotFound(r.Client.Delete(ctx, rook)); err != nil {
			return err
		}
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: keysSecretName(user), Namespace: user.Namespace}}
	return client.IgnoreNotFound(r.Client.Delete(ctx, secret))
}

func (r *UserReconciler) dropPolicy(ctx context.Context, namespace, rgwName string) {
	account, ready, err := ReadAccount(ctx, r.Client, namespace)
	if err != nil || !ready {
		return
	}
	if err := r.S3.DeleteUserPolicy(ctx, r.Endpoint, Region, account.Root, rgwName, PolicyName); err != nil {
		logf.FromContext(ctx).Info("policy delete failed", "user", rgwName, "error", err.Error())
	}
}

func (r *UserReconciler) converge(ctx context.Context, user *storagev1.BucketUser) (userState, error) {
	project, found, err := LoadProject(ctx, r.Client, user.Namespace)
	if err != nil {
		return userState{}, err
	}
	if !found {
		return userBlocked(reasonNamespaceNotProj, "the namespace carries no tenant and project labels", steadyRequeue), nil
	}
	if problem, err := storeProblem(ctx, r.Client); err != nil || problem.reason != "" {
		return userState{outcome: problem}, err
	}
	if legacy, err := r.isLegacy(ctx, user); err != nil || legacy {
		return userBlocked(reasonLegacyUser, legacyUserMessage, steadyRequeue), err
	}
	account, ready, err := EnsureAccount(ctx, r.Client, project)
	if err != nil || !ready {
		blockedBy, err := accountBlocked(err)
		return userState{outcome: blockedBy}, err
	}
	return r.converged(ctx, user, project, account)
}

func ownsRookUser(rook *unstructured.Unstructured, user *storagev1.BucketUser) bool {
	owner := platform.OwnerOf(rook)
	return owner.Kind == "BucketUser" && owner.Name == user.Name && owner.Namespace == user.Namespace && owner.UID == user.UID
}

func (r *UserReconciler) adoptionRefusal(ctx context.Context, user *storagev1.BucketUser, project Project, account Account) (outcome, error) {
	rgwName := rgwUserOf(user)
	rook, found, err := getRook(ctx, r.Client, cephObjectStoreUserGVK, client.ObjectKey{Namespace: StoreNamespace, Name: rgwName})
	if err != nil {
		return outcome{}, err
	}
	if found && ownsRookUser(rook, user) {
		return outcome{}, nil
	}
	if found {
		return outcome{reason: reasonUserClaimed, message: "the RGW user " + rgwName + " belongs to another object", requeue: steadyRequeue}, nil
	}
	exists, err := r.S3.UserExists(ctx, r.Endpoint, Region, account.Root, rgwName)
	switch {
	case err != nil:
		return outcome{reason: failureReason(err, "AdoptCheckFailed"), message: err.Error(), requeue: pendingRequeue}, nil
	case !exists:
		return outcome{reason: reasonAdoptUserMissing, message: "the account of this project holds no RGW user " + rgwName, requeue: steadyRequeue}, nil
	}
	return r.claimRookUser(ctx, user, project)
}

func (r *UserReconciler) claimRookUser(ctx context.Context, user *storagev1.BucketUser, project Project) (outcome, error) {
	err := r.Client.Create(ctx, CephUser(user, project), client.FieldOwner(storagev1.ObjectStorageFieldManager))
	if apierrors.IsAlreadyExists(err) {
		return outcome{reason: reasonUserClaimed, message: "the RGW user " + rgwUserOf(user) + " belongs to another object", requeue: steadyRequeue}, nil
	}
	return outcome{}, err
}

func (r *UserReconciler) converged(ctx context.Context, user *storagev1.BucketUser, project Project, account Account) (userState, error) {
	if user.Annotations[AdoptUserAnnotation] != "" {
		if refusal, err := r.adoptionRefusal(ctx, user, project, account); err != nil || refusal.reason != "" {
			return userState{outcome: refusal}, err
		}
	}
	if err := ssa.Apply(ctx, r.Client, CephUser(user, project), storagev1.ObjectStorageFieldManager); err != nil {
		return userState{}, err
	}
	rgwName := rgwUserOf(user)
	rook, found, err := getRook(ctx, r.Client, cephObjectStoreUserGVK, client.ObjectKey{Namespace: StoreNamespace, Name: rgwName})
	if err != nil {
		return userState{}, err
	}
	if found && !user.Spec.Suspended {
		if err := r.clearMask(ctx, rook); err != nil {
			return userState{}, err
		}
	}
	if !found || rookPhase(rook) != "Ready" {
		return userBlocked("UserPending", "the object store has not created the user yet", pendingRequeue), nil
	}
	keys, complete, err := rookKeys(ctx, r.Client, rgwName)
	if err != nil {
		return userState{}, err
	}
	if !complete {
		return userBlocked("CredentialsMissing", "the credentials Secret "+CredentialsSecretName(rgwName)+" is missing or incomplete", pendingRequeue), nil
	}
	rules, err := rulesFrom(ctx, r.Rules)
	if err != nil {
		return userState{}, err
	}
	if err := ssa.Apply(ctx, r.Client, keysSecret(user, project, keys, PublicEndpoint(rules, r.Endpoint)), storagev1.ObjectStorageFieldManager); err != nil {
		return userState{}, err
	}
	state := userState{secret: keysSecretName(user), arn: UserARN(account.ID, rgwName)}
	state.outcome, err = r.applyPolicy(ctx, user, account, rgwName)
	return state, err
}

func (r *UserReconciler) clearMask(ctx context.Context, rook *unstructured.Unstructured) error {
	if _, present, _ := unstructured.NestedSlice(rook.Object, "spec", "opMask"); !present {
		return nil
	}
	patch := []byte(`{"spec":{"opMask":null}}`)
	return r.Client.Patch(ctx, rook, client.RawPatch(types.MergePatchType, patch), client.FieldOwner(storagev1.ObjectStorageFieldManager))
}

func userBlocked(reason, message string, requeue time.Duration) userState {
	return userState{outcome: outcome{reason: reason, message: message, requeue: requeue}}
}

func (r *UserReconciler) isLegacy(ctx context.Context, user *storagev1.BucketUser) (bool, error) {
	if user.Spec.Permission == "" {
		return true, nil
	}
	rgwName := rgwUserOf(user)
	_, old, err := getRook(ctx, r.Client, cephObjectStoreUserGVK, client.ObjectKey{Namespace: user.Namespace, Name: rgwName})
	if err != nil || old {
		return old, err
	}
	current, found, err := getRook(ctx, r.Client, cephObjectStoreUserGVK, client.ObjectKey{Namespace: StoreNamespace, Name: rgwName})
	if err != nil || !found {
		return false, err
	}
	return !hasAccountRef(current), nil
}

func (r *UserReconciler) applyPolicy(ctx context.Context, user *storagev1.BucketUser, account Account, rgwName string) (outcome, error) {
	scope, err := bucketsInScope(ctx, r.Client, user)
	if err != nil {
		return outcome{}, err
	}
	wanted, err := UserPolicy(user.Spec.Permission, scope)
	if err != nil {
		return outcome{reason: reasonPolicyFailed, message: err.Error(), requeue: steadyRequeue}, nil
	}
	stored, found, callErr := r.S3.GetUserPolicy(ctx, r.Endpoint, Region, account.Root, rgwName, PolicyName)
	if callErr == nil && (!found || !samePolicy(stored, wanted)) {
		callErr = r.S3.PutUserPolicy(ctx, r.Endpoint, Region, account.Root, rgwName, PolicyName, wanted)
	}
	if callErr != nil {
		return outcome{reason: failureReason(callErr, reasonPolicyFailed), message: callErr.Error(), requeue: pendingRequeue}, nil
	}
	return outcome{reason: reasonReady, requeue: steadyRequeue}, nil
}

func (r *UserReconciler) report(ctx context.Context, user *storagev1.BucketUser, state userState) ctrl.Result {
	err := updateStatus(ctx, r.Client, user, func(latest *storagev1.BucketUser) {
		latest.Status.ObservedGeneration = latest.Generation
		if state.secret != "" {
			latest.Status.CredentialsSecret = state.secret
			latest.Status.ARN = state.arn
		}
		ready := condition(commonv1.ConditionReady, state.ready(), state.reason, state.message, latest.Generation)
		if state.suspended {
			ready.Reason = commonv1.ReasonProjectSuspended
		}
		commonv1.SetCondition(&latest.Status.Conditions, ready)
	})
	if err != nil {
		logf.FromContext(ctx).Info("status write failed", "error", err.Error())
	}
	return ctrl.Result{RequeueAfter: state.requeue}
}

func (r *UserReconciler) usersInNamespace(ctx context.Context, namespace client.Object) []reconcile.Request {
	var users storagev1.BucketUserList
	if err := r.Client.List(ctx, &users, client.InNamespace(namespace.GetName())); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(users.Items))
	for _, user := range users.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&user)})
	}
	return requests
}

func (r *UserReconciler) usersOfBucket(ctx context.Context, obj client.Object) []reconcile.Request {
	var users storagev1.BucketUserList
	if err := r.Client.List(ctx, &users, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(users.Items))
	for _, user := range users.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&user)})
	}
	return requests
}

func (r *UserReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).Named("objectstorage-user").
		For(&storagev1.BucketUser{}).
		Watches(&storagev1.Bucket{}, handler.EnqueueRequestsFromMapFunc(r.usersOfBucket)).
		Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.usersInNamespace), builder.WithPredicates(predicate.LabelChangedPredicate{})).
		Complete(r)
}
