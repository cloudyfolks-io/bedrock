package native

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const (
	ConditionSpecSupported = "SpecSupported"

	reasonReady           = "Ready"
	reasonNotAvailable    = "RegistryNotAvailable"
	reasonRegistryMissing = "RegistryNotFound"
	reasonSecretNameTaken = "SecretNameTaken"
	reasonUnsupported     = "NotEnforced"
	reasonSupported       = "Supported"
	credentialRequeue     = 10 * time.Minute
)

// RegistryReconciler gives a Registry its repository namespace. It keeps no
// state in Distribution: the namespace exists as soon as a token names it.
type RegistryReconciler struct {
	Client client.Client
}

func (r *RegistryReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var registry registryv1.Registry
	if err := r.Client.Get(ctx, req.NamespacedName, &registry); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !registry.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	binding, err := bindingOf(ctx, r.Client, &registry)
	if err != nil {
		return ctrl.Result{}, err
	}
	prefix := binding.RepositoryNamespace()
	if registry.Labels[LabelRepositoryNamespace] != prefix {
		before := registry.DeepCopy()
		if registry.Labels == nil {
			registry.Labels = map[string]string{}
		}
		registry.Labels[LabelRepositoryNamespace] = prefix
		if err := r.Client.Patch(ctx, &registry, client.MergeFrom(before), client.FieldOwner(fieldManager)); err != nil {
			return ctrl.Result{}, err
		}
	}
	host, _, ok, err := available(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	ready := metav1.Condition{Type: commonv1.ConditionReady, Status: metav1.ConditionTrue, Reason: reasonReady, Message: "push to " + host + "/" + prefix + "/<repository>", ObservedGeneration: registry.Generation}
	if !ok {
		ready.Status, ready.Reason, ready.Message = metav1.ConditionFalse, reasonNotAvailable, "the addon registry-native is off or the Setting "+hostSetting+" is empty"
	}
	supported := metav1.Condition{Type: ConditionSpecSupported, Status: metav1.ConditionTrue, Reason: reasonSupported, Message: "every field of the spec applies", ObservedGeneration: registry.Generation}
	if ignored := ignoredFields(registry.Spec); len(ignored) > 0 {
		supported.Status, supported.Reason = metav1.ConditionFalse, reasonUnsupported
		supported.Message = "the native registry does not enforce: " + strings.Join(ignored, ", ")
	}
	conditions := []metav1.Condition{}
	commonv1.SetCondition(&conditions, ready)
	commonv1.SetCondition(&conditions, supported)
	status := &registryv1.Registry{
		TypeMeta:   metav1.TypeMeta{APIVersion: registryv1.GroupVersion.String(), Kind: "Registry"},
		ObjectMeta: metav1.ObjectMeta{Namespace: registry.Namespace, Name: registry.Name},
		Status: registryv1.RegistryStatus{
			CommonStatus: commonv1.CommonStatus{ObservedGeneration: registry.Generation, Conditions: conditions},
			ProjectName:  prefix,
		},
	}
	if ok {
		status.Status.Host = host
	}
	if err := ssa.ApplyStatus(ctx, r.Client, status, fieldManager); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: credentialRequeue}, nil
}

func ignoredFields(spec registryv1.RegistryProjectSpec) []string {
	var ignored []string
	if spec.Name != "" {
		ignored = append(ignored, "name")
	}
	if spec.QuotaGB != nil {
		ignored = append(ignored, "quotaGB")
	}
	if spec.Retention != nil {
		ignored = append(ignored, "retention")
	}
	if spec.Webhook != nil {
		ignored = append(ignored, "webhook")
	}
	if spec.ForceDestroy {
		ignored = append(ignored, "forceDestroy")
	}
	return ignored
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

func watchPlatform(build *builder.Builder, c client.Client, list client.ObjectList) *builder.Builder {
	named := predicate.NewPredicateFuncs(func(obj client.Object) bool { return obj.GetName() == addons.RegistryNative })
	return build.
		Watches(&platformv1.Addon{}, handler.EnqueueRequestsFromMapFunc(every(c, list)), builder.WithPredicates(named, predicate.GenerationChangedPredicate{})).
		Watches(&platformv1.Setting{}, handler.EnqueueRequestsFromMapFunc(every(c, list)), builder.WithPredicates(predicate.NewPredicateFuncs(watchedSetting)))
}

func (r *RegistryReconciler) SetupWithManager(mgr ctrl.Manager) error {
	build := ctrl.NewControllerManagedBy(mgr).Named("registry-native").For(&registryv1.Registry{})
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
	return ctrl.Result{RequeueAfter: credentialRequeue}, nil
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
		return reasonNotAvailable, "the addon registry-native is off or the Setting " + hostSetting + " is empty", nil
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
	build := ctrl.NewControllerManagedBy(mgr).Named("registry-native-credential").For(&registryv1.RegistryCredential{})
	return watchPlatform(build, r.Client, &registryv1.RegistryCredentialList{}).Complete(r)
}
