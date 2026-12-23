package account

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/factor"
	"github.com/cloudyfolks-io/bedrock/internal/authn/httpjson"
	"github.com/cloudyfolks-io/bedrock/internal/authn/methods"
	"github.com/cloudyfolks-io/bedrock/internal/authn/policy"
	"github.com/cloudyfolks-io/bedrock/internal/authn/store"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// What a user proves before a sign-in method is added or removed: a TOTP code,
// the password, or, at an OIDC provider, that the sign-in is recent.
const (
	proofTOTP     = "totp"
	proofPassword = "password"
	proofSession  = "session"

	sessionProofAge = 5 * time.Minute

	// A removal is done well within its lock, which outlives only a replica
	// that dies in the middle.
	removalTimeout = 10 * time.Second
	removalLock    = 30 * time.Second
)

type proofBody struct {
	Password string `json:"password"`
	Code     string `json:"code"`
}

type factorView struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	Enrolled    bool   `json:"enrolled"`
	Pending     bool   `json:"pending"`
}

type addedView struct {
	Display   factor.Display `json:"display"`
	ExpiresAt metav1.Time    `json:"expiresAt"`
}

type confirmedView struct {
	State         string   `json:"state"`
	RecoveryCodes []string `json:"recoveryCodes,omitempty"`
}

func addFactor(w http.ResponseWriter, r *http.Request, deps Deps, who caller) {
	provider, ok := allowedProvider(w, r, deps, who)
	if !ok || !prove(w, r, deps, who) {
		return
	}
	credential, err := pendingFactor(r.Context(), deps, who.user, provider)
	if err != nil {
		internal(w, r, err)
		return
	}
	enrolment, err := factorClient(deps, provider).Enrol(r.Context(), string(credential.UID), factor.EnrolmentRequest{Username: who.user.Spec.Username, Email: who.user.Spec.Email})
	switch {
	case errors.Is(err, factor.ErrEmailRequired):
		httpjson.WriteError(w, http.StatusUnprocessableEntity, factor.CodeEmailRequired)
	case errors.Is(err, factor.ErrEmailTaken):
		httpjson.WriteError(w, http.StatusUnprocessableEntity, factor.CodeEmailTaken)
	case err != nil:
		factorUnavailable(w)
	default:
		httpjson.Write(w, http.StatusOK, addedView{Display: enrolment.Display, ExpiresAt: enrolment.ExpiresAt})
	}
}

// confirmFactor is the only thing that enrols an outside factor: an add-on
// cannot do it without the user.
func confirmFactor(w http.ResponseWriter, r *http.Request, deps Deps, who caller) {
	ctx := r.Context()
	credential, found, err := ownFactor(ctx, deps.Client, who.user.Name, r.PathValue("name"))
	if err != nil {
		internal(w, r, err)
		return
	}
	if !found {
		httpjson.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	if credential.Status.EnrolledAt != nil {
		httpjson.Write(w, http.StatusOK, confirmedView{State: factor.StateReady})
		return
	}
	if !ownedBy(credential, who.user) {
		httpjson.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	provider, ok := allowedProvider(w, r, deps, who)
	if !ok {
		return
	}
	state, err := factorClient(deps, provider).Subject(ctx, string(credential.UID))
	switch {
	case errors.Is(err, factor.ErrNotFound):
		httpjson.WriteError(w, http.StatusConflict, "enrolment_lost")
		return
	case err != nil:
		factorUnavailable(w)
		return
	case state != factor.StateReady:
		httpjson.Write(w, http.StatusOK, confirmedView{State: factor.StatePending})
		return
	}
	// A recovery code answers a second factor only.
	needsCodes := false
	if credential.Spec.SecondFactor {
		hasCodes, err := hasEnrolled(ctx, deps.Client, who.user.Name, iamv1.MethodRecovery)
		if err != nil {
			internal(w, r, err)
			return
		}
		needsCodes = !hasCodes
	}
	// Taken before the write, so that a busy server leaves the factor pending
	// and the codes are not lost.
	if needsCodes {
		release, ok := slot(ctx, deps)
		if !ok {
			refuse(w, methods.FailureRateLimited)
			return
		}
		defer release()
	}
	// A TOTP setup from before needed no proof, and must not end as a second
	// factor next to this one.
	if credential.Spec.SecondFactor {
		if err := deletePendingTOTP(ctx, deps.Client, who.user.Name); err != nil {
			internal(w, r, err)
			return
		}
	}
	now := metav1.NewTime(deps.Clock())
	credential.Status.EnrolledAt = &now
	// The update fails for a Credential that was removed or replaced during the
	// call to the add-on.
	err = deps.Client.Status().Update(ctx, &credential, client.FieldOwner(iamv1.AuthnFieldManager))
	switch {
	case apierrors.IsNotFound(err), apierrors.IsConflict(err):
		httpjson.WriteError(w, http.StatusConflict, "enrolment_lost")
		return
	case err != nil:
		internal(w, r, err)
		return
	}
	view := confirmedView{State: factor.StateReady}
	if needsCodes {
		enrollment, err := enroll(ctx, deps, who, iamv1.MethodRecovery)
		if err != nil {
			internal(w, r, err)
			return
		}
		view.RecoveryCodes = enrollment.RecoveryCodes
	}
	httpjson.Write(w, http.StatusOK, view)
}

// removeFactor works without the add-on and without the provider: the
// Credential alone holds the factor.
func removeFactor(w http.ResponseWriter, r *http.Request, deps Deps, who caller) {
	// The proof reads the body, which a client can hold back for long, so
	// nothing is looked at before it.
	if !prove(w, r, deps, who) {
		return
	}
	name := r.PathValue("name")
	credential, ok := deleteFactor(w, r, deps, who, name)
	if !ok {
		return
	}
	ctx := r.Context()
	var provider iamv1.FactorProvider
	err := deps.Client.Get(ctx, clientKey(name), &provider)
	if client.IgnoreNotFound(err) != nil {
		internal(w, r, err)
		return
	}
	if err == nil {
		// Cleanup only: the client logs a failure and no security depends on it.
		_ = factorClient(deps, provider).Delete(ctx, string(credential.UID))
	}
	w.WriteHeader(http.StatusNoContent)
}

// deleteFactor deletes the Credential of an outside method, unless it is the
// last second factor that the user needs.
func deleteFactor(w http.ResponseWriter, r *http.Request, deps Deps, who caller, name string) (iamv1.Credential, bool) {
	var none iamv1.Credential
	ctx, unlock, ok := lockRemovals(w, r, deps, who)
	if !ok {
		return none, false
	}
	defer unlock()
	credential, found, err := ownFactor(ctx, deps.Client, who.user.Name, name)
	if err != nil {
		internal(w, r, err)
		return none, false
	}
	if !found {
		httpjson.WriteError(w, http.StatusNotFound, "not_found")
		return none, false
	}
	hasTOTP, others, err := otherSecondFactors(ctx, deps.Client, who.user.Name, name)
	if err != nil {
		internal(w, r, err)
		return none, false
	}
	enrolled := credential.Status.EnrolledAt != nil
	if enrolled && credential.Spec.SecondFactor && !hasTOTP {
		left, err := secondFactorLeft(ctx, deps, who.user, others)
		if err != nil {
			internal(w, r, err)
			return none, false
		}
		if !left {
			httpjson.WriteError(w, http.StatusConflict, "second_factor_required")
			return none, false
		}
	}
	if err := client.IgnoreNotFound(deps.Client.Delete(ctx, &credential)); err != nil {
		internal(w, r, err)
		return none, false
	}
	if enrolled && !hasTOTP && len(others) == 0 {
		if err := deleteCredential(ctx, deps.Client, who.user.Name, iamv1.MethodRecovery); err != nil {
			internal(w, r, err)
			return none, false
		}
	}
	return credential, true
}

// lockRemovals lets one removal of a second factor of the user run at a time,
// on all replicas. Two at once would each count the factor of the other as the
// one that stays. The lock is an annotation on the User, which an update with
// its resource version takes. What the removal reads and writes uses the
// returned context.
func lockRemovals(w http.ResponseWriter, r *http.Request, deps Deps, who caller) (context.Context, func(), bool) {
	busy := func() (context.Context, func(), bool) {
		httpjson.WriteError(w, http.StatusConflict, "conflict")
		return nil, nil, false
	}
	var user iamv1.User
	if err := deps.Client.Get(r.Context(), clientKey(who.user.Name), &user); err != nil {
		internal(w, r, err)
		return nil, nil, false
	}
	now := deps.Clock()
	if until, err := time.Parse(time.RFC3339Nano, user.Annotations[iamv1.AnnotationFactorRemoval]); err == nil && now.Before(until) {
		return busy()
	}
	metav1.SetMetaDataAnnotation(&user.ObjectMeta, iamv1.AnnotationFactorRemoval, now.Add(removalLock).UTC().Format(time.RFC3339Nano))
	err := deps.Client.Update(r.Context(), &user, client.FieldOwner(iamv1.AuthnFieldManager))
	switch {
	case apierrors.IsConflict(err):
		return busy()
	case err != nil:
		internal(w, r, err)
		return nil, nil, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), removalTimeout)
	return ctx, func() {
		cancel()
		patch := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"`+iamv1.AnnotationFactorRemoval+`":null}}}`))
		release, cancelRelease := context.WithTimeout(context.WithoutCancel(r.Context()), removalTimeout)
		defer cancelRelease()
		if err := deps.Client.Patch(release, &user, patch, client.FieldOwner(iamv1.AuthnFieldManager)); err != nil {
			slog.Warn("factor removal lock not released", "user", user.Name, "error", err)
		}
	}, true
}

// secondFactorLeft reports whether a user without TOTP can give up an outside
// second factor: no policy asks for one and no other outside one is enrolled,
// or one of the others can confirm now.
func secondFactorLeft(ctx context.Context, deps Deps, user iamv1.User, others []string) (bool, error) {
	settings, err := deps.Settings(ctx)
	if err != nil {
		return false, err
	}
	groups, err := deps.Store.Groups(ctx)
	if err != nil {
		return false, err
	}
	if len(others) == 0 && !policy.SecondFactorRequired(settings, user, groups, iamv1.OAuthClient{}) {
		return true, nil
	}
	usable, err := store.UsableSecondFactors(ctx, deps.Client, user, policy.EffectiveGroups(user, groups), others)
	return len(usable) > 0, err
}

func otherSecondFactors(ctx context.Context, c client.Client, user, without string) (bool, []string, error) {
	hasTOTP, err := hasEnrolled(ctx, c, user, iamv1.MethodTOTP)
	if err != nil {
		return false, nil, err
	}
	outside, err := secondMethods(ctx, c, user)
	if err != nil {
		return false, nil, err
	}
	return hasTOTP, slices.DeleteFunc(outside, func(method string) bool { return method == without }), nil
}

func isOutside(method string) bool {
	return method != iamv1.MethodPassword && method != iamv1.MethodTOTP && method != iamv1.MethodRecovery
}

// ownFactor finds the outside Credential of the user for the method of a path.
func ownFactor(ctx context.Context, c client.Client, user, method string) (iamv1.Credential, bool, error) {
	var credential iamv1.Credential
	if !isOutside(method) {
		return credential, false, nil
	}
	err := c.Get(ctx, clientKey(iamv1.CredentialName(user, method)), &credential)
	if err != nil {
		return iamv1.Credential{}, false, client.IgnoreNotFound(err)
	}
	return credential, credential.Spec.UserRef == user && credential.Spec.Method == method, nil
}

// ownedBy is false for a Credential of an earlier user of the same name, which
// the sign-in does not accept.
func ownedBy(credential iamv1.Credential, user iamv1.User) bool {
	return slices.ContainsFunc(credential.OwnerReferences, func(owner metav1.OwnerReference) bool { return owner.UID == user.UID })
}

// allowedProvider answers for a provider of the path that the user cannot use.
func allowedProvider(w http.ResponseWriter, r *http.Request, deps Deps, who caller) (iamv1.FactorProvider, bool) {
	var provider iamv1.FactorProvider
	name := r.PathValue("name")
	if !isOutside(name) {
		httpjson.WriteError(w, http.StatusNotFound, "not_found")
		return provider, false
	}
	err := deps.Client.Get(r.Context(), clientKey(name), &provider)
	if apierrors.IsNotFound(err) {
		httpjson.WriteError(w, http.StatusNotFound, "not_found")
		return provider, false
	}
	if err != nil {
		internal(w, r, err)
		return provider, false
	}
	subject, err := deps.Store.Subject(r.Context(), who.user.Name)
	if err != nil {
		internal(w, r, err)
		return provider, false
	}
	if !store.InProviderGroups(provider, subject.Groups) {
		httpjson.WriteError(w, http.StatusForbidden, "not_allowed")
		return provider, false
	}
	return provider, true
}

// pendingFactor returns the Credential to which the add-on adds a device. A new
// one is pending, and is the one of this user only: a user that is created again
// under the same name does not get it.
func pendingFactor(ctx context.Context, deps Deps, user iamv1.User, provider iamv1.FactorProvider) (iamv1.Credential, error) {
	credential, found, err := ownFactor(ctx, deps.Client, user.Name, provider.Name)
	if err != nil {
		return iamv1.Credential{}, err
	}
	if found {
		if ownedBy(credential, user) {
			return credential, nil
		}
		if err := client.IgnoreNotFound(deps.Client.Delete(ctx, &credential)); err != nil {
			return iamv1.Credential{}, err
		}
	}
	name := iamv1.CredentialName(user.Name, provider.Name)
	fresh := iamv1.Credential{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       release.SystemNamespace,
			Name:            name,
			Labels:          map[string]string{commonv1.LabelKind: "Credential", commonv1.LabelName: commonv1.LabelValue(name)},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: iamv1.GroupVersion.String(), Kind: "User", Name: user.Name, UID: user.UID}},
		},
		Spec: iamv1.CredentialSpec{UserRef: user.Name, Method: provider.Name, SecondFactor: slices.Contains(provider.Spec.Uses, iamv1.FactorUseSecondFactor)},
	}
	err = deps.Client.Create(ctx, &fresh, client.FieldOwner(iamv1.AuthnFieldManager))
	if apierrors.IsAlreadyExists(err) {
		// Another add of the same method, from a second tab, came first.
		other, found, getErr := ownFactor(ctx, deps.Client, user.Name, provider.Name)
		if getErr != nil {
			return iamv1.Credential{}, getErr
		}
		if found && ownedBy(other, user) {
			return other, nil
		}
	}
	if err != nil {
		return iamv1.Credential{}, err
	}
	return fresh, nil
}

func deletePendingTOTP(ctx context.Context, c client.Client, user string) error {
	enrolled, err := hasEnrolled(ctx, c, user, iamv1.MethodTOTP)
	if err != nil || enrolled {
		return err
	}
	return deleteCredential(ctx, c, user, iamv1.MethodTOTP)
}

// viewFactors lists the providers that the user can add, and every outside
// Credential of the user, also one whose provider is gone or no longer allows
// the user: it can still demand a second factor.
func viewFactors(ctx context.Context, c client.Client, groups []string, credentials []iamv1.Credential) ([]factorView, error) {
	var providers iamv1.FactorProviderList
	if err := c.List(ctx, &providers, client.InNamespace(release.SystemNamespace)); err != nil {
		return nil, err
	}
	views := map[string]factorView{}
	names := map[string]string{}
	for _, provider := range providers.Items {
		names[provider.Name] = provider.Spec.DisplayName
		if store.InProviderGroups(provider, groups) {
			views[provider.Name] = factorView{Name: provider.Name, DisplayName: provider.Spec.DisplayName}
		}
	}
	for _, credential := range credentials {
		method := credential.Spec.Method
		if !isOutside(method) {
			continue
		}
		enrolled := credential.Status.EnrolledAt != nil
		views[method] = factorView{Name: method, DisplayName: cmp.Or(names[method], method), Enrolled: enrolled, Pending: !enrolled}
	}
	sorted := make([]factorView, 0, len(views))
	for _, view := range views {
		sorted = append(sorted, view)
	}
	slices.SortFunc(sorted, func(a, b factorView) int { return cmp.Compare(a.Name, b.Name) })
	return sorted, nil
}

// proofKind counts TOTP only when it was set up before the sign-in: a session
// can set up its own without any proof.
func proofKind(ctx context.Context, c client.Client, user iamv1.User, session iamv1.Session) (string, error) {
	var totp iamv1.Credential
	err := c.Get(ctx, clientKey(iamv1.CredentialName(user.Name, iamv1.MethodTOTP)), &totp)
	switch {
	case client.IgnoreNotFound(err) != nil:
		return "", err
	case totp.Status.EnrolledAt != nil && totp.Status.EnrolledAt.Before(&session.Spec.AuthTime):
		return proofTOTP, nil
	case user.Spec.Source == "":
		return proofPassword, nil
	}
	var source iamv1.IdentityProvider
	// The account page still loads for a user whose provider is gone.
	if err := c.Get(ctx, clientKey(user.Spec.Source), &source); client.IgnoreNotFound(err) != nil {
		return "", err
	}
	if source.Spec.Type == iamv1.IdentityProviderTypeOIDC {
		return proofSession, nil
	}
	return proofPassword, nil
}

// prove checks the proof of a request and answers when it fails. A session
// cookie alone, which can be stolen, changes no sign-in method.
func prove(w http.ResponseWriter, r *http.Request, deps Deps, who caller) bool {
	var body proofBody
	if r.ContentLength != 0 {
		decoded, err := httpjson.Decode[proofBody](w, r)
		if err != nil {
			httpjson.WriteDecodeError(w, err)
			return false
		}
		body = decoded
	}
	kind, err := proofKind(r.Context(), deps.Client, who.user, who.session)
	if err != nil {
		internal(w, r, err)
		return false
	}
	method, given := iamv1.MethodTOTP, methods.Answer{Type: methods.ChallengeTOTP, Code: body.Code}
	switch {
	case kind == proofSession:
		if deps.Clock().Sub(who.session.Spec.AuthTime.Time) >= sessionProofAge {
			httpjson.WriteError(w, http.StatusForbidden, "sign_in_again")
			return false
		}
		return true
	case kind == proofPassword && body.Password == "", kind == proofTOTP && body.Code == "":
		httpjson.WriteError(w, http.StatusForbidden, "proof_required")
		return false
	case kind == proofPassword:
		method, given = iamv1.MethodPassword, methods.Answer{Type: methods.ChallengePassword, Username: who.user.Spec.Username, Password: body.Password}
		if who.user.Spec.Source != "" {
			method = iamv1.MethodLDAP
			break
		}
		release, ok := slot(r.Context(), deps)
		if !ok {
			refuse(w, methods.FailureRateLimited)
			return false
		}
		defer release()
	}
	result, err := complete(r, deps, who, method, given)
	if err != nil {
		internal(w, r, err)
		return false
	}
	if result.Subject == nil {
		refuse(w, failureOf(result))
		return false
	}
	return true
}

// slot holds one of the argon2 slots of the server. No call to an add-on is made
// while one is held.
func slot(ctx context.Context, deps Deps) (func(), bool) {
	if deps.Slot == nil {
		return func() {}, true
	}
	return deps.Slot(ctx)
}

func factorClient(deps Deps, provider iamv1.FactorProvider) *factor.Client {
	return factor.New(provider, deps.FactorCertDir).DialingWith(deps.FactorDial)
}

func factorUnavailable(w http.ResponseWriter) {
	httpjson.WriteError(w, http.StatusServiceUnavailable, "factor_unavailable")
}
