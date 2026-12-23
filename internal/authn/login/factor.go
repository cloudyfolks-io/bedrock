package login

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/factor"
	"github.com/cloudyfolks-io/bedrock/internal/authn/httpjson"
	"github.com/cloudyfolks-io/bedrock/internal/authn/methods"
	"github.com/cloudyfolks-io/bedrock/internal/authn/policy"
	"github.com/cloudyfolks-io/bedrock/internal/authn/secret"
	"github.com/cloudyfolks-io/bedrock/internal/authn/store"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const (
	AnswerFactorStart      = "factor-start"
	AnswerFactorCancel     = "factor-cancel"
	ConsoleClientID        = "bedrock-console"
	errorDenied            = "denied"
	errorFactorUnavailable = "factor_unavailable"
	errorMethodRevoked     = "method_revoked"
	factorTTL              = 2 * time.Minute
	matchCodeLength        = 4
	challengeIDBytes       = 32
	// The bucket of second factor starts, apart from the sign-in starts.
	secondStartBucket = "second-factor-start"
)

// ConsoleRedirectURI is where the console of the platform domain takes its code.
func ConsoleRedirectURI(host string) string {
	return "https://console." + host + "/oauth/callback"
}

// consoleAuthorization reports an authorization request of the console: its
// client and exact redirect URI, the code flow with PKCE S256 and no device.
// An outside method signs in nowhere else.
func consoleAuthorization(clientID, redirectURI string, spec iamv1.AuthRequestSpec, oauth iamv1.OAuthClientSpec) bool {
	if clientID == "" || redirectURI == "" || spec.ClientID != clientID || oauth.ClientID != clientID ||
		spec.RedirectURI != redirectURI || !slices.Contains(oauth.RedirectURIs, redirectURI) ||
		!slices.Contains(oauth.GrantTypes, iamv1.GrantAuthorizationCode) ||
		spec.DeviceRequest != "" || spec.ResponseType != "code" || spec.CodeChallengeMethod != "S256" {
		return false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(spec.CodeChallenge)
	return err == nil && len(raw) == sha256.Size && base64.RawURLEncoding.EncodeToString(raw) == spec.CodeChallenge
}

func consoleSignIn(settings policy.Settings, spec iamv1.AuthRequestSpec, oauth iamv1.OAuthClientSpec) bool {
	return settings.Host != "" && consoleAuthorization(ConsoleClientID, ConsoleRedirectURI(settings.Host), spec, oauth)
}

func signInFactors(ctx context.Context, c client.Client) ([]iamv1.FactorProvider, error) {
	var list iamv1.FactorProviderList
	if err := c.List(ctx, &list, client.InNamespace(release.SystemNamespace)); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(list.Items, func(provider iamv1.FactorProvider) bool {
		return !slices.Contains(provider.Spec.Uses, iamv1.FactorUseSignIn)
	}), nil
}

// checkPrimaryLogin checks that a first method that can be taken away, the
// built-in sAxess or an outside one, still holds.
func checkPrimaryLogin(ctx context.Context, deps Deps, request iamv1.AuthRequest, state iamv1.LoginState) error {
	if err := checkSAxessLogin(ctx, deps, request, state); err != nil {
		return err
	}
	if state.PrimaryCredential == "" {
		return nil
	}
	facts, err := loadFacts(ctx, deps, request, nil)
	if err != nil {
		return err
	}
	if !consoleSignIn(facts.Settings, request.Spec, facts.Client.Spec) {
		return store.ErrOutsideRevoked
	}
	checked := request.DeepCopy()
	checked.Status.Login = state
	return store.CheckAuthRequestSubject(ctx, deps.Client, *checked, false)
}

func isFactorAnswer(given methods.Answer) bool {
	return given.Type == AnswerFactorStart || given.Type == AnswerFactorCancel || given.Type == methods.ChallengeFactor
}

func factorEnded(state iamv1.LoginState, now time.Time) bool {
	return state.Step == methods.ChallengeFactor && state.Factor != nil && !now.Before(state.Factor.ExpiresAt.Time)
}

// answerFactor is apart from answer because it checks no password: a call to an
// add-on must not hold a slot of the credential gate.
func answerFactor(w http.ResponseWriter, r *http.Request, deps Deps) {
	request, ok := boundRequest(w, r, deps)
	if !ok {
		return
	}
	if !CheckCSRF(request.Status.Login.CSRFHash, r.Header.Get("X-CSRF-Token")) {
		httpjson.WriteError(w, http.StatusForbidden, "csrf")
		return
	}
	given, err := httpjson.Decode[methods.Answer](w, r)
	if err != nil {
		httpjson.WriteDecodeError(w, err)
		return
	}
	state := request.Status.Login
	if err := checkPrimaryLogin(r.Context(), deps, request, state); err != nil {
		writeCommitError(w, r, err)
		return
	}
	fresh := request.Status.Subject == "" && len(state.Completed) == 0
	second := request.Status.Subject != "" && len(state.Required) > 0
	switch {
	case fresh && given.Type == AnswerFactorStart && state.Step == methods.ChallengeUsername:
		err = startFactor(w, r, deps, request, given)
	case fresh && given.Type == methods.ChallengeFactor && state.Step == methods.ChallengeFactor && state.Factor != nil:
		err = checkFactor(w, r, deps, request)
	case fresh && given.Type == AnswerFactorCancel && state.Step == methods.ChallengeFactor:
		err = cancelFactor(w, r, deps, request)
	// The user of a second factor is the one of the sign-in, so no username.
	case second && given.Type == AnswerFactorStart && given.Username == "" && (state.Step == methods.ChallengeTOTP || state.Step == methods.ChallengeFactor):
		err = startSecondFactor(w, r, deps, request, given)
	case second && given.Type == methods.ChallengeFactor && state.Step == methods.ChallengeFactor && state.Factor != nil:
		err = checkFactor(w, r, deps, request)
	case second && given.Type == AnswerFactorCancel && isSecondFactorStep(state.Step):
		err = leaveSecondFactor(w, r, deps, request)
	default:
		err = errUnexpectedAnswer
	}
	switch {
	case errors.Is(err, errUnexpectedAnswer):
		httpjson.WriteError(w, http.StatusBadRequest, "unexpected_answer")
	case err != nil:
		writeCommitError(w, r, err)
	}
}

// cancelFactor leaves a wait for the username step, so that a user whose add-on
// fails can sign in another way. It calls no add-on.
func cancelFactor(w http.ResponseWriter, r *http.Request, deps Deps, request iamv1.AuthRequest) error {
	facts, err := loadFacts(r.Context(), deps, request, nil)
	if err != nil {
		return err
	}
	respond(w, r, deps, request, Start(facts))
	return nil
}

func isSecondFactorStep(step string) bool {
	return step == methods.ChallengeFactor || step == methods.ChallengeTOTP || step == methods.ChallengeRecovery
}

// leaveSecondFactor goes back from a wait or a code screen. It calls no add-on.
func leaveSecondFactor(w http.ResponseWriter, r *http.Request, deps Deps, request iamv1.AuthRequest) error {
	facts, err := subjectFacts(r.Context(), deps, request)
	if err != nil {
		return err
	}
	// The TOTP step has nothing to leave without an outside second factor.
	state := request.Status.Login
	if state.Step == methods.ChallengeTOTP && len(offeredSecondFactors(facts, state)) == 0 {
		return errUnexpectedAnswer
	}
	respond(w, r, deps, request, next(state, facts))
	return nil
}

func startSecondFactor(w http.ResponseWriter, r *http.Request, deps Deps, request iamv1.AuthRequest, given methods.Answer) error {
	ctx := r.Context()
	state := request.Status.Login
	facts, err := subjectFacts(ctx, deps, request)
	if err != nil {
		return err
	}
	current := ask(state, facts)
	provider, offered := factorProvider(offeredSecondFactors(facts, state), given.Method)
	if !offered {
		unchanged(w, r, current, errorFactorUnavailable)
		return nil
	}
	now := deps.Clock()
	if !deps.Limiter.Allow(AttemptKey(ClientIP(r), secondStartBucket+"\x00"+attemptUser(request)), now) {
		unchanged(w, r, current, methods.FailureRateLimited)
		return nil
	}
	deadline := minTime(now.Add(factorTTL), request.Spec.ExpiresAt.Time).Truncate(time.Second)
	if !now.Before(deadline) {
		respond(w, r, deps, request, failed(state, errorExpired))
		return nil
	}
	_, credential, usable, err := secondSubject(ctx, deps, request.Status.Subject, provider.Name)
	if err != nil {
		return err
	}
	if !usable {
		unchanged(w, r, current, errorFactorUnavailable)
		return nil
	}
	code, err := secret.FromAlphabet(deps.Random, "0123456789", matchCodeLength)
	if err != nil {
		return err
	}
	id, err := newChallengeID(deps)
	if err != nil {
		return err
	}
	// Before the add-on is called, as for a sign-in.
	if request.Status.Login.CSRFHash, err = claimAnswer(ctx, deps, request); err != nil {
		return err
	}
	wait := iamv1.LoginFactor{Method: provider.Name, Challenge: id, Subject: string(credential.UID), Code: code, ExpiresAt: metav1.NewTime(deadline)}
	expiresAt, err := factorClient(deps, provider).StartChallenge(ctx, id, factor.ChallengeRequest{
		Subject: wait.Subject, Use: iamv1.FactorUseSecondFactor, Code: code, ExpiresAt: wait.ExpiresAt,
	})
	if err != nil {
		failure := errorFactorUnavailable
		if errors.Is(err, factor.ErrBusy) {
			failure = methods.FailureRateLimited
		}
		current.Challenge.Error = challengeError(failure)
		respond(w, r, deps, request, current)
		return nil
	}
	wait.ExpiresAt = metav1.NewTime(minTime(deadline, expiresAt.Time))
	waiting := at(state, methods.ChallengeFactor)
	waiting.Factor = &wait
	respond(w, r, deps, request, ask(waiting, facts))
	return nil
}

func newChallengeID(deps Deps) (string, error) {
	id := make([]byte, challengeIDBytes)
	if _, err := io.ReadFull(deps.Random, id); err != nil {
		return "", err
	}
	return hex.EncodeToString(id), nil
}

// startFactor shows the same wait for a name that cannot use the method, so the
// answer does not tell who has it.
func startFactor(w http.ResponseWriter, r *http.Request, deps Deps, request iamv1.AuthRequest, given methods.Answer) error {
	ctx := r.Context()
	facts, err := loadFacts(ctx, deps, request, nil)
	if err != nil {
		return err
	}
	username := usernameOf(given.Username)
	provider, offered := factorProvider(facts.Factors, given.Method)
	if username == "" || !offered {
		return errUnexpectedAnswer
	}
	now := deps.Clock()
	if !deps.Limiter.Allow(AttemptKey(ClientIP(r), AnswerFactorStart+"\x00"+username), now) ||
		!deps.FactorStarts.Allow(secret.SHA256Hex(username), now) {
		unchanged(w, r, Start(facts), methods.FailureRateLimited)
		return nil
	}
	deadline := minTime(now.Add(factorTTL), request.Spec.ExpiresAt.Time).Truncate(time.Second)
	if !now.Before(deadline) {
		respond(w, r, deps, request, failed(request.Status.Login, errorExpired))
		return nil
	}
	code, err := secret.FromAlphabet(deps.Random, "0123456789", matchCodeLength)
	if err != nil {
		return err
	}
	_, credential, usable, err := outsideSubject(ctx, deps, username, provider.Name)
	if err != nil {
		return err
	}
	// Before the add-on is called, so that two starts at the same time put only
	// one request on the phone.
	if request.Status.Login.CSRFHash, err = claimAnswer(ctx, deps, request); err != nil {
		return err
	}
	wait := iamv1.LoginFactor{Method: provider.Name, Code: code, ExpiresAt: metav1.NewTime(deadline)}
	if usable {
		id, err := newChallengeID(deps)
		if err != nil {
			return err
		}
		wait.Challenge, wait.Subject = id, string(credential.UID)
		// The expiry of the add-on is not taken into the wait: the page shows it,
		// and only a name that can use the method would have another one.
		_, err = factorClient(deps, provider).StartChallenge(ctx, wait.Challenge, factor.ChallengeRequest{
			Subject: wait.Subject, Use: iamv1.FactorUseSignIn, Code: code, ExpiresAt: wait.ExpiresAt,
		})
		switch {
		case errors.Is(err, factor.ErrBusy):
			// Anybody can bring this about by starting often, so the page shows
			// the wait of a name that cannot use the method.
			wait.Challenge, wait.Subject = "", ""
		case err != nil:
			step := Start(facts)
			step.Challenge.Error = challengeError(errorFactorUnavailable)
			respond(w, r, deps, request, step)
			return nil
		}
	}
	respond(w, r, deps, request, AfterFactorStart(username, wait, facts))
	return nil
}

func checkFactor(w http.ResponseWriter, r *http.Request, deps Deps, request iamv1.AuthRequest) error {
	ctx := r.Context()
	state := request.Status.Login
	wait := *state.Factor
	now := deps.Clock()
	if factorEnded(state, now) {
		respond(w, r, deps, request, failed(state, errorExpired))
		return nil
	}
	facts, err := subjectFacts(ctx, deps, request)
	if err != nil {
		return err
	}
	pending := ask(state, facts)
	second := request.Status.Subject != ""
	use, providers := iamv1.FactorUseSignIn, facts.Factors
	if second {
		// Not the usable ones only: an approval is checked against the
		// Credential and then refused.
		use = iamv1.FactorUseSecondFactor
		if providers, err = secondFactorProviders(ctx, deps.Client, wait.Method); err != nil {
			return err
		}
	}
	if !deps.Limiter.Allow(AttemptKey(ClientIP(r), methods.ChallengeFactor+"\x00"+use+"\x00"+attemptUser(request)), now) {
		unchanged(w, r, pending, methods.FailureRateLimited)
		return nil
	}
	provider, offered := factorProvider(providers, wait.Method)
	if !offered {
		unchanged(w, r, pending, errorFactorUnavailable)
		return nil
	}
	if wait.Subject == "" {
		unchanged(w, r, pending, "")
		return nil
	}
	answer, err := factorClient(deps, provider).Challenge(ctx, wait.Challenge, wait.Subject)
	switch {
	case errors.Is(err, factor.ErrNotFound):
		respond(w, r, deps, request, failed(state, errorExpired))
		return nil
	case err != nil:
		unchanged(w, r, pending, errorFactorUnavailable)
		return nil
	case answer == factor.StateDenied:
		respond(w, r, deps, request, failed(state, errorDenied))
		return nil
	case answer != factor.StateApproved:
		unchanged(w, r, pending, "")
		return nil
	}
	if request.Status.Login.CSRFHash, err = claimAnswer(ctx, deps, request); err != nil {
		return err
	}
	now = deps.Clock()
	if factorEnded(state, now) {
		respond(w, r, deps, request, failed(state, errorExpired))
		return nil
	}
	var subject methods.Subject
	var credential iamv1.Credential
	var usable bool
	if second {
		subject, credential, usable, err = secondSubject(ctx, deps, request.Status.Subject, wait.Method)
	} else {
		subject, credential, usable, err = outsideSubject(ctx, deps, state.Username, wait.Method)
	}
	if err != nil {
		return err
	}
	if !usable || string(credential.UID) != wait.Subject {
		respond(w, r, deps, request, failed(state, errorMethodRevoked))
		return nil
	}
	if !second {
		request.Status.Login.Primary, request.Status.Login.PrimaryCredential = wait.Method, wait.Subject
	}
	result := methods.Result{Subject: &methods.Subject{User: subject.User, AMR: []string{wait.Method}}}
	step, updated, err := afterResult(ctx, deps, request, wait.Method, result, now)
	if err != nil {
		return err
	}
	respond(w, r, deps, updated, step)
	return nil
}

// unchanged answers the current step again, with its token and no write.
func unchanged(w http.ResponseWriter, r *http.Request, step Step, code string) {
	step.Challenge.Error = challengeError(code)
	httpjson.Write(w, http.StatusOK, withCSRF(step.Challenge, r.Header.Get("X-CSRF-Token")))
}

func secondFactorProviders(ctx context.Context, c client.Client, method string) ([]iamv1.FactorProvider, error) {
	var provider iamv1.FactorProvider
	if err := c.Get(ctx, objectKey(method), &provider); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !slices.Contains(provider.Spec.Uses, iamv1.FactorUseSecondFactor) {
		return nil, nil
	}
	return []iamv1.FactorProvider{provider}, nil
}

// secondSubject returns false for a user that cannot confirm with the method.
func secondSubject(ctx context.Context, deps Deps, name, method string) (methods.Subject, iamv1.Credential, bool, error) {
	subject, err := deps.Store.Subject(ctx, name)
	switch {
	case apierrors.IsNotFound(err), errors.Is(err, store.ErrUserDisabled):
		return methods.Subject{}, iamv1.Credential{}, false, nil
	case err != nil:
		return methods.Subject{}, iamv1.Credential{}, false, err
	}
	credential, usable, err := store.OutsideCredential(ctx, deps.Client, subject.User, subject.Groups, method, iamv1.FactorUseSecondFactor)
	return subject, credential, usable, err
}

// outsideSubject returns false for a name that cannot sign in with the method.
func outsideSubject(ctx context.Context, deps Deps, username, method string) (methods.Subject, iamv1.Credential, bool, error) {
	subject, err := deps.Store.Subject(ctx, iamv1.UserObjectName(username))
	switch {
	case apierrors.IsNotFound(err), errors.Is(err, store.ErrUserDisabled):
		return methods.Subject{}, iamv1.Credential{}, false, nil
	case err != nil:
		return methods.Subject{}, iamv1.Credential{}, false, err
	case subject.User.Spec.Username != username:
		return methods.Subject{}, iamv1.Credential{}, false, nil
	}
	credential, usable, err := store.OutsideCredential(ctx, deps.Client, subject.User, subject.Groups, method, iamv1.FactorUseSignIn)
	return subject, credential, usable, err
}

func factorClient(deps Deps, provider iamv1.FactorProvider) *factor.Client {
	return factor.New(provider, deps.FactorCertDir).DialingWith(deps.FactorDial)
}
