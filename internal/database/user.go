package database

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/database/credential"
	"github.com/cloudyfolks-io/bedrock/internal/database/engine"
	"github.com/cloudyfolks-io/bedrock/internal/database/exec"
	"github.com/cloudyfolks-io/bedrock/internal/database/postgres"
)

const UserKind = "DatabaseUser"

func statusEqual(current, desired client.Object) bool {
	switch typed := current.(type) {
	case *databasev1.DatabaseUser:
		return equality.Semantic.DeepEqual(typed.Status, desired.(*databasev1.DatabaseUser).Status)
	case *databasev1.DatabaseSchema:
		return equality.Semantic.DeepEqual(typed.Status, desired.(*databasev1.DatabaseSchema).Status)
	}
	return false
}

type UserReconciler struct {
	Client client.Client
	Engine EngineFactory
}

func UsernameOf(user databasev1.DatabaseUser) string {
	if user.Spec.Username != "" {
		return user.Spec.Username
	}
	return user.Name
}

func UserSecretName(user databasev1.DatabaseUser) string { return user.Name + "-db" }

func GrantsHash(username string, grants []databasev1.DatabaseGrant) string {
	entries := make([]string, len(grants))
	for i, grant := range grants {
		entries[i] = grant.Database + ":" + grant.Level
	}
	sort.Strings(entries)
	sum := sha256.Sum256([]byte(username + "|" + strings.Join(entries, ",")))
	return hex.EncodeToString(sum[:])[:16]
}

func passwordDigest(user databasev1.DatabaseUser, password string) string {
	sum := sha256.Sum256([]byte(string(user.UID) + "|" + password))
	return hex.EncodeToString(sum[:])
}

func validateUser(user databasev1.DatabaseUser) string {
	username := UsernameOf(user)
	if !postgres.ValidIdentifier(username) {
		return "the user name " + username + " must match ^[a-z][a-z0-9_]{1,62}$; set spec.username"
	}
	return ""
}

func (r *UserReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var user databasev1.DatabaseUser
	if err := r.Client.Get(ctx, req.NamespacedName, &user); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !user.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, user)
	}
	outcome, err := r.converge(ctx, &user)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.writeStatus(ctx, user, outcome); err != nil {
		return ctrl.Result{}, err
	}
	return result(outcome), nil
}

func (r *UserReconciler) writeStatus(ctx context.Context, user databasev1.DatabaseUser, outcome accessOutcome) error {
	return updateStatus(ctx, r.Client, client.ObjectKeyFromObject(&user), func() *databasev1.DatabaseUser { return &databasev1.DatabaseUser{} }, func(current *databasev1.DatabaseUser) {
		commonv1.SetCondition(&current.Status.Conditions, readyCondition(outcome, current.Generation))
		current.Status.ObservedGeneration = current.Generation
		current.Status.Username = UsernameOf(*current)
		if outcome.ready() {
			current.Status.CredentialsSecret = UserSecretName(*current)
		}
	})
}

func (r *UserReconciler) converge(ctx context.Context, user *databasev1.DatabaseUser) (accessOutcome, error) {
	if problem := validateUser(*user); problem != "" {
		return accessOutcome{reason: ReasonInvalidSpec, message: problem, requeue: accessBackoff}, nil
	}
	db, blocked, err := resolveDatabase(ctx, r.Client, user.Namespace, user.Spec.DatabaseRef)
	if err != nil || blocked != nil {
		return orBlocked(blocked), err
	}
	if problem := userProblem(db.Spec.Engine, *user); problem != "" {
		return accessOutcome{reason: ReasonInvalidSpec, message: problem, requeue: accessBackoff}, nil
	}
	endpoint, found := endpointOf(db)
	if !found {
		return accessOutcome{reason: ReasonEndpointPending, message: "the database has no address yet", requeue: accessPending}, nil
	}
	if missing, err := r.missingGrantDatabase(ctx, *user); err != nil || missing != "" {
		if err != nil {
			return accessOutcome{}, err
		}
		return accessOutcome{reason: ReasonGrantDatabaseNotFound, message: "the database " + missing + " is neither app nor a ready DatabaseSchema of " + db.Name, requeue: accessPending}, nil
	}
	if !controllerutil.ContainsFinalizer(user, finalizerUser) {
		if err := patchUserFinalizer(ctx, r.Client, user, controllerutil.AddFinalizer); err != nil {
			return accessOutcome{}, err
		}
	}
	chosen, blocked, err := r.chosenPassword(ctx, *user)
	if err != nil || blocked != nil {
		return orBlocked(blocked), err
	}
	engineAccess, err := r.Engine(ctx, db)
	if err != nil {
		return accessOutcome{}, err
	}
	state, err := ensureUserSecret(ctx, r.Client, *user, db.Spec.Engine, project(db), endpoint, chosen)
	if errors.Is(err, errUserSecretTaken) {
		return accessOutcome{reason: ReasonNameTaken, message: "the Secret " + UserSecretName(*user) + " exists and this user does not own it", requeue: accessBackoff}, nil
	}
	if err != nil {
		return accessOutcome{}, err
	}
	outcome, err := r.syncEngine(ctx, userSync{Access: engineAccess, User: user, State: state, Chosen: chosen, Kind: db.Spec.Engine, Endpoint: endpoint})
	if err != nil {
		if failure := engineFailure(err); failure != nil {
			return *failure, nil
		}
		return accessOutcome{}, err
	}
	return outcome, nil
}

func adopting(obj metav1.Object) bool {
	return obj.GetAnnotations()[databasev1.AnnotationAdopt] == "true"
}

func (r *UserReconciler) chosenPassword(ctx context.Context, user databasev1.DatabaseUser) (string, *accessOutcome, error) {
	ref := user.Spec.PasswordSecretRef
	if ref == nil {
		return "", nil, nil
	}
	var secret corev1.Secret
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: user.Namespace, Name: ref.Name}, &secret)
	switch {
	case apierrors.IsNotFound(err):
		return "", &accessOutcome{reason: ReasonPasswordSecretNotFound, message: "the Secret " + ref.Name + " does not exist in the project", requeue: accessPending}, nil
	case err != nil:
		return "", nil, err
	}
	password := string(secret.Data["password"])
	if err := credential.ValidateChosen(password); err != nil {
		return "", &accessOutcome{reason: ReasonInvalidSpec, message: "the key password of the Secret " + ref.Name + ": " + err.Error(), requeue: accessBackoff}, nil
	}
	return password, nil, nil
}

func orBlocked(blocked *accessOutcome) accessOutcome {
	if blocked == nil {
		return accessOutcome{}
	}
	return *blocked
}

func project(db databasev1.Database) Project {
	return Project{Namespace: db.Namespace, Tenant: db.Labels[commonv1.LabelTenant], Name: db.Labels[commonv1.LabelProject]}
}

type Endpoint struct {
	Host string
	Port int32
}

func endpointOf(db databasev1.Database) (Endpoint, bool) {
	if len(db.Status.Addresses) == 0 || db.Status.Addresses[0].IP == "" {
		return Endpoint{}, false
	}
	return Endpoint{Host: db.Status.Addresses[0].IP, Port: db.Status.Addresses[0].Port}, true
}

func (r *UserReconciler) missingGrantDatabase(ctx context.Context, user databasev1.DatabaseUser) (string, error) {
	var schemas databasev1.DatabaseSchemaList
	if err := r.Client.List(ctx, &schemas, client.InNamespace(user.Namespace)); err != nil {
		return "", err
	}
	ready := map[string]bool{"app": true}
	for _, schema := range schemas.Items {
		if schema.Spec.DatabaseRef == user.Spec.DatabaseRef && schema.DeletionTimestamp.IsZero() && schema.Status.Name != "" && conditionTrue(schema.Status.Conditions) {
			ready[schema.Status.Name] = true
		}
	}
	for _, grant := range user.Spec.Grants {
		if !ready[grant.Database] {
			return grant.Database, nil
		}
	}
	return "", nil
}

func conditionTrue(conditions []metav1.Condition) bool {
	return commonv1.IsConditionTrue(conditions, commonv1.ConditionReady)
}

type userSecretState struct {
	Password string
}

func connectionDatabase(user databasev1.DatabaseUser) string {
	if len(user.Spec.Grants) == 0 {
		return engine.DefaultDatabase
	}
	names := make([]string, len(user.Spec.Grants))
	for i, grant := range user.Spec.Grants {
		names[i] = grant.Database
	}
	slices.Sort(names)
	return names[0]
}

func userSecretData(user databasev1.DatabaseUser, kind, password string, endpoint Endpoint) map[string][]byte {
	username := UsernameOf(user)
	return map[string][]byte{
		"username": []byte(username),
		"password": []byte(password),
		"host":     []byte(endpoint.Host),
		"port":     []byte(strconv.Itoa(int(endpoint.Port))),
		"uri":      []byte(ConnectionURI(kind, username, password, endpoint.Host, endpoint.Port, connectionDatabase(user))),
	}
}

var errUserSecretTaken = errors.New("a Secret of that name exists and the user does not own it")

func ensureUserSecret(ctx context.Context, c client.Client, user databasev1.DatabaseUser, kind string, project Project, endpoint Endpoint, chosen string) (userSecretState, error) {
	key := client.ObjectKey{Namespace: user.Namespace, Name: UserSecretName(user)}
	token := user.Annotations[databasev1.AnnotationResetPassword]
	var state userSecretState
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var secret corev1.Secret
		err := c.Get(ctx, key, &secret)
		if apierrors.IsNotFound(err) {
			password := chosen
			if password == "" {
				var err error
				if password, err = credential.Password(); err != nil {
					return err
				}
			}
			created := userSecret(user, project, userSecretData(user, kind, password, endpoint), map[string]string{annotationResetApplied: token})
			state = userSecretState{Password: password}
			return c.Create(ctx, created, client.FieldOwner(databasev1.DatabaseFieldManager))
		}
		if err != nil {
			return err
		}
		if !metav1.IsControlledBy(&secret, &user) {
			return errUserSecretTaken
		}
		before := secret.DeepCopy()
		if secret.Annotations == nil {
			secret.Annotations = map[string]string{}
		}
		password := string(secret.Data["password"])
		switch {
		case chosen != "":
			password = chosen
		case token != "" && token != secret.Annotations[annotationResetApplied]:
			if password, err = credential.Password(); err != nil {
				return err
			}
			secret.Annotations[annotationResetApplied] = token
		}
		secret.Data = userSecretData(user, kind, password, endpoint)
		state = userSecretState{Password: password}
		if equality.Semantic.DeepEqual(before.Data, secret.Data) && equality.Semantic.DeepEqual(before.Annotations, secret.Annotations) {
			return nil
		}
		return c.Patch(ctx, &secret, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}), client.FieldOwner(databasev1.DatabaseFieldManager))
	})
	return state, err
}

func userSecret(user databasev1.DatabaseUser, project Project, data map[string][]byte, annotations map[string]string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: UserSecretName(user), Namespace: user.Namespace,
			Labels:          commonv1.TenantLabels(UserKind, user.Name, project.Tenant, project.Name),
			Annotations:     annotations,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(&user, databasev1.GroupVersion.WithKind(UserKind))},
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}
}

func recordUserState(ctx context.Context, c client.Client, user *databasev1.DatabaseUser, edit func(*databasev1.DatabaseUserStatus)) error {
	return updateStatus(ctx, c, client.ObjectKeyFromObject(user), func() *databasev1.DatabaseUser { return &databasev1.DatabaseUser{} }, func(current *databasev1.DatabaseUser) {
		edit(&current.Status)
		edit(&user.Status)
	})
}

func writeRoleIntent(ctx context.Context, c client.Client, user *databasev1.DatabaseUser) error {
	return recordUserState(ctx, c, user, func(status *databasev1.DatabaseUserStatus) { status.RoleCreateIntent = string(user.UID) })
}

func removeRoleIntent(ctx context.Context, c client.Client, user *databasev1.DatabaseUser) error {
	return recordUserState(ctx, c, user, func(status *databasev1.DatabaseUserStatus) { status.RoleCreateIntent = "" })
}

func recordPasswordSynced(ctx context.Context, c client.Client, user *databasev1.DatabaseUser, password string) error {
	digest := passwordDigest(*user, password)
	return recordUserState(ctx, c, user, func(status *databasev1.DatabaseUserStatus) { status.PasswordDigest = digest })
}

type userSync struct {
	Access   Engine
	User     *databasev1.DatabaseUser
	State    userSecretState
	Chosen   string
	Kind     string
	Endpoint Endpoint
}

func (r *UserReconciler) syncEngine(ctx context.Context, in userSync) (accessOutcome, error) {
	user := in.User
	desired := accountHash(*user)
	spec := userSpecOf(*user, in.State.Password)
	if user.Status.AppliedGrants == "" {
		held, blocked, err := r.createRole(ctx, in, spec)
		if err != nil || blocked != nil {
			return orBlocked(blocked), err
		}
		return readyOutcome(), r.recordCreated(ctx, user, desired, held)
	}
	if user.Status.PasswordDigest == "" {
		if err := recordPasswordSynced(ctx, r.Client, user, in.State.Password); err != nil {
			return accessOutcome{}, err
		}
	} else if in.State.Password != "" && user.Status.PasswordDigest != passwordDigest(*user, in.State.Password) {
		if err := resetAccountPassword(ctx, in.Access, spec.Name, spec.Password); err != nil {
			return accessOutcome{}, err
		}
		if err := recordPasswordSynced(ctx, r.Client, user, in.State.Password); err != nil {
			return accessOutcome{}, err
		}
	}
	if user.Status.AppliedGrants != desired {
		if err := setAccountGrants(ctx, in.Access, spec); err != nil {
			return accessOutcome{}, err
		}
		return readyOutcome(), r.recordGrants(ctx, user, desired)
	}
	return readyOutcome(), nil
}

func (r *UserReconciler) recordGrants(ctx context.Context, user *databasev1.DatabaseUser, hash string) error {
	return updateStatus(ctx, r.Client, client.ObjectKeyFromObject(user), func() *databasev1.DatabaseUser { return &databasev1.DatabaseUser{} }, func(current *databasev1.DatabaseUser) {
		current.Status.AppliedGrants = hash
		user.Status.AppliedGrants = hash
	})
}

func (r *UserReconciler) recordCreated(ctx context.Context, user *databasev1.DatabaseUser, grants, password string) error {
	digest := passwordDigest(*user, password)
	return recordUserState(ctx, r.Client, user, func(status *databasev1.DatabaseUserStatus) {
		status.AppliedGrants = grants
		status.PasswordDigest = digest
		status.RoleCreateIntent = ""
	})
}

func (r *UserReconciler) createRole(ctx context.Context, in userSync, spec engine.UserSpec) (string, *accessOutcome, error) {
	ours := in.User.Status.RoleCreateIntent == string(in.User.UID)
	if !ours {
		if err := writeRoleIntent(ctx, r.Client, in.User); err != nil {
			return "", nil, err
		}
	}
	err := createAccount(ctx, in.Access, spec)
	if err == nil {
		return in.State.Password, nil, nil
	}
	if !engine.IsExists(err) {
		return "", nil, err
	}
	switch {
	case ours:
		if err := resetAccountPassword(ctx, in.Access, spec.Name, spec.Password); err != nil {
			return "", nil, err
		}
	case !adopting(in.User):
		if err := removeRoleIntent(ctx, r.Client, in.User); err != nil {
			return "", nil, err
		}
		return "", &accessOutcome{reason: ReasonNameTaken, message: "the user " + spec.Name + " exists in the engine; an administrator can set the annotation " + databasev1.AnnotationAdopt + " to adopt it", requeue: accessBackoff}, nil
	case in.Chosen != "":
		if err := resetAccountPassword(ctx, in.Access, spec.Name, spec.Password); err != nil {
			return "", nil, err
		}
	default:
		if err := keepEnginePassword(ctx, r.Client, *in.User, in.Kind, in.Endpoint); err != nil {
			return "", nil, err
		}
		return "", nil, setAccountGrants(ctx, in.Access, spec)
	}
	return in.State.Password, nil, setAccountGrants(ctx, in.Access, spec)
}

func keepEnginePassword(ctx context.Context, c client.Client, user databasev1.DatabaseUser, kind string, endpoint Endpoint) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var secret corev1.Secret
		if err := c.Get(ctx, client.ObjectKey{Namespace: user.Namespace, Name: UserSecretName(user)}, &secret); err != nil {
			return err
		}
		before := secret.DeepCopy()
		secret.Data = userSecretData(user, kind, "", endpoint)
		if secret.Annotations == nil {
			secret.Annotations = map[string]string{}
		}
		return c.Patch(ctx, &secret, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}), client.FieldOwner(databasev1.DatabaseFieldManager))
	})
}

func patchUserFinalizer(ctx context.Context, c client.Client, user *databasev1.DatabaseUser, change func(client.Object, string) bool) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := c.Get(ctx, client.ObjectKeyFromObject(user), user); err != nil {
			return client.IgnoreNotFound(err)
		}
		before := user.DeepCopy()
		if !change(user, finalizerUser) {
			return nil
		}
		return c.Patch(ctx, user, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}), client.FieldOwner(databasev1.DatabaseFieldManager))
	})
}

func (r *UserReconciler) finalize(ctx context.Context, user databasev1.DatabaseUser) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(&user, finalizerUser) {
		return ctrl.Result{}, nil
	}
	release := func() (ctrl.Result, error) {
		return ctrl.Result{}, patchUserFinalizer(ctx, r.Client, &user, controllerutil.RemoveFinalizer)
	}
	if user.Status.AppliedGrants == "" {
		return release()
	}
	var db databasev1.Database
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: user.Namespace, Name: user.Spec.DatabaseRef}, &db)
	if apierrors.IsNotFound(err) || err == nil && !db.DeletionTimestamp.IsZero() {
		return release()
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	_, blocked, err := resolveDatabase(ctx, r.Client, user.Namespace, user.Spec.DatabaseRef)
	if err != nil {
		return ctrl.Result{}, err
	}
	if blocked != nil {
		return result(*blocked), r.writeStatus(ctx, user, *blocked)
	}
	outcome, err := r.dropRole(ctx, db, user)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !outcome.ready() {
		return result(outcome), r.writeStatus(ctx, user, outcome)
	}
	return release()
}

func (r *UserReconciler) dropRole(ctx context.Context, db databasev1.Database, user databasev1.DatabaseUser) (accessOutcome, error) {
	engineAccess, err := r.Engine(ctx, db)
	if err != nil {
		return accessOutcome{}, err
	}
	err = dropAccount(ctx, engineAccess, UsernameOf(user))
	switch {
	case err == nil, engine.IsNotFound(err):
		return readyOutcome(), nil
	case exec.IsKind(err, exec.KindOwnsObjects):
		return accessOutcome{reason: ReasonUserOwnsObjects, message: "the user still owns objects that could not be moved", requeue: accessBackoff}, nil
	}
	if failure := engineFailure(err); failure != nil {
		return *failure, nil
	}
	return accessOutcome{}, err
}
