package login

import (
	"slices"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/methods"
	"github.com/cloudyfolks-io/bedrock/internal/authn/policy"
)

const (
	stepRecoveryCodes      = "recovery-codes"
	answerProvider         = "providers"
	errorExpired           = "expired"
	maxSecondFactorGuesses = 5
	// requiredSecondFactor stands in LoginState.Required for any second factor.
	requiredSecondFactor = "second-factor"
)

type Facts struct {
	User          *iamv1.User
	Groups        []iamv1.Group
	Client        iamv1.OAuthClient
	Settings      policy.Settings
	Enrolled      []string
	Providers     []iamv1.IdentityProvider
	LDAPProviders []string
	Device        *iamv1.DeviceRequest
	SAxess        bool
	Factors       []iamv1.FactorProvider
	// SecondMethods are the outside methods that are a second factor of the
	// user, and SecondFactors are those of them that can confirm now.
	SecondMethods []string
	SecondFactors []iamv1.FactorProvider
}

type Step struct {
	State     iamv1.LoginState
	Challenge methods.Challenge
	Begin     string
	Complete  bool
}

func Start(facts Facts) Step {
	return Step{
		State:     iamv1.LoginState{Step: methods.ChallengeUsername},
		Challenge: methods.Challenge{Type: methods.ChallengeUsername, Providers: providerChoices(facts.Providers), SAxess: facts.SAxess, SignInMethods: factorChoices(facts.Factors)},
	}
}

func usernameLimited(facts Facts) Step {
	step := Start(facts)
	step.State.Error = methods.FailureRateLimited
	step.Challenge.Error = challengeError(methods.FailureRateLimited)
	return step
}

func AfterUsername(_ iamv1.LoginState, username string, facts Facts) Step {
	primary, provider := primaryFor(facts)
	return Step{
		State:     iamv1.LoginState{Step: methods.ChallengePassword, Username: username, Primary: primary, Provider: provider},
		Challenge: methods.Challenge{Type: methods.ChallengePassword, Username: username},
	}
}

// AfterFactorStart waits for an add-on. The method is not the primary one until
// the add-on approves.
func AfterFactorStart(username string, wait iamv1.LoginFactor, facts Facts) Step {
	return ask(iamv1.LoginState{Step: methods.ChallengeFactor, Username: username, Factor: &wait}, facts)
}

func AfterMethod(state iamv1.LoginState, method string, result methods.Result, facts Facts) Step {
	switch {
	case result.Failure == methods.FailureDisabled:
		return failed(state, methods.FailureDisabled)
	case result.Failure != "" && method == iamv1.MethodOIDC:
		return providersStep(facts, result.Failure)
	case result.Failure == methods.FailureInvalidCode && isGuessStep(state.Step):
		return guessed(state, facts)
	case result.Failure != "":
		return retry(state, result.Failure, facts)
	case result.Challenge != nil:
		return Step{State: state, Challenge: *result.Challenge}
	case result.Subject == nil:
		return failed(state, methods.FailureInvalidCredentials)
	case result.Subject.User.Spec.Disabled:
		return failed(state, methods.FailureDisabled)
	case len(state.Completed) == 0 && method == state.Primary:
		return next(primaryDone(state, method, Required(facts, state, result.Subject.AMR)), facts)
	case len(state.Required) == 0 || !isSecondFactor(facts, state, method):
		return failed(state, methods.FailureInvalidCredentials)
	case state.Step == methods.ChallengeTOTPEnroll && method != iamv1.MethodTOTP:
		return failed(state, methods.FailureInvalidCredentials)
	case state.Step == methods.ChallengeTOTPEnroll:
		return recoveryCodesStep(factorDone(state, method))
	}
	return next(factorDone(state, method), facts)
}

func AfterDeviceApprove(state iamv1.LoginState) Step {
	return Step{State: at(state, methods.ChallengeDone), Challenge: methods.Challenge{Type: methods.ChallengeDone}, Complete: true}
}

func AfterDeviceDeny(state iamv1.LoginState) Step {
	return Step{State: at(state, methods.ChallengeDone), Challenge: methods.Challenge{Type: methods.ChallengeDone}}
}

func Required(facts Facts, state iamv1.LoginState, amr []string) []string {
	switch {
	case facts.User == nil:
		return nil
	case state.Primary == iamv1.MethodOIDC && policy.SecondFactorSatisfied(amr):
		return nil
	case slices.Contains(facts.Enrolled, iamv1.MethodTOTP), hasSecondMethod(facts, state),
		policy.SecondFactorRequired(facts.Settings, *facts.User, facts.Groups, facts.Client):
		return []string{requiredSecondFactor}
	}
	return nil
}

// outsidePrimary is the outside method that was the first one. It is not a
// second factor of its own sign-in.
func outsidePrimary(state iamv1.LoginState) string {
	if state.PrimaryCredential == "" {
		return ""
	}
	return state.Primary
}

func hasSecondMethod(facts Facts, state iamv1.LoginState) bool {
	primary := outsidePrimary(state)
	return slices.ContainsFunc(facts.SecondMethods, func(method string) bool { return method != primary })
}

func offeredSecondFactors(facts Facts, state iamv1.LoginState) []iamv1.FactorProvider {
	primary := outsidePrimary(state)
	return slices.DeleteFunc(slices.Clone(facts.SecondFactors), func(provider iamv1.FactorProvider) bool { return provider.Name == primary })
}

func afterProvider(_ iamv1.LoginState, name string, facts Facts) Step {
	if !slices.ContainsFunc(facts.Providers, enabledProvider(name, iamv1.MethodOIDC)) {
		return providersStep(facts, methods.FailureProviderError)
	}
	return Step{
		State:     iamv1.LoginState{Step: methods.ChallengeRedirect, Primary: iamv1.MethodOIDC, Provider: name},
		Challenge: methods.Challenge{Type: methods.ChallengeRedirect},
		Begin:     iamv1.MethodOIDC,
	}
}

func toRecovery(state iamv1.LoginState, facts Facts) Step {
	return ask(at(state, methods.ChallengeRecovery), facts)
}

func afterRecoveryCodes(state iamv1.LoginState, facts Facts) Step {
	return next(state, facts)
}

func resume(state iamv1.LoginState, facts Facts) Step {
	switch state.Step {
	case "", methods.ChallengeUsername:
		return Start(facts)
	case methods.ChallengeProviders:
		return providersStep(facts, state.Error)
	case methods.ChallengeRedirect:
		return Step{State: state, Challenge: methods.Challenge{Type: methods.ChallengeRedirect}, Begin: state.Primary}
	case methods.ChallengeDeviceConfirm:
		return resumeDevice(state, facts.Device)
	case methods.ChallengeFactor:
		if state.Factor == nil && len(state.Required) == 0 {
			return failed(state, errorExpired)
		}
	case methods.ChallengeTOTPEnroll:
		if hasSecondMethod(facts, state) {
			return next(state, facts)
		}
	case methods.ChallengeErrorType:
		return failed(state, state.Error)
	case methods.ChallengeDone:
		return Step{State: state, Challenge: methods.Challenge{Type: methods.ChallengeDone}}
	}
	return ask(state, facts)
}

func resumeDevice(state iamv1.LoginState, device *iamv1.DeviceRequest) Step {
	if device == nil {
		return failed(state, errorExpired)
	}
	return confirmDevice(state, *device)
}

func failed(state iamv1.LoginState, code string) Step {
	return Step{
		State:     iamv1.LoginState{Step: methods.ChallengeErrorType, Username: state.Username, Error: code},
		Challenge: methods.Challenge{Type: methods.ChallengeErrorType, Error: challengeError(code)},
	}
}

func retry(state iamv1.LoginState, code string, facts Facts) Step {
	current := at(state, state.Step)
	current.Error = code
	challenge := challengeFor(current, facts)
	challenge.Error = challengeError(code)
	return Step{State: current, Challenge: challenge}
}

func guessed(state iamv1.LoginState, facts Facts) Step {
	counted := at(state, state.Step)
	counted.Failures = state.Failures + 1
	if counted.Failures >= maxSecondFactorGuesses {
		return failed(counted, errorExpired)
	}
	return retry(counted, methods.FailureInvalidCode, facts)
}

func next(state iamv1.LoginState, facts Facts) Step {
	switch {
	case facts.User != nil && facts.User.Spec.Disabled:
		return failed(state, methods.FailureDisabled)
	case len(state.Required) > 0 && slices.Contains(facts.Enrolled, iamv1.MethodTOTP):
		return ask(at(state, methods.ChallengeTOTP), facts)
	case len(state.Required) > 0 && hasSecondMethod(facts, state):
		return ask(at(state, methods.ChallengeFactor), facts)
	case len(state.Required) > 0:
		return ask(at(state, methods.ChallengeTOTPEnroll), facts)
	case facts.Device != nil:
		return confirmDevice(at(state, methods.ChallengeDeviceConfirm), *facts.Device)
	}
	return Step{State: at(state, methods.ChallengeDone), Challenge: methods.Challenge{Type: methods.ChallengeDone}, Complete: true}
}

func ask(state iamv1.LoginState, facts Facts) Step {
	return Step{State: state, Challenge: challengeFor(state, facts)}
}

func challengeFor(state iamv1.LoginState, facts Facts) methods.Challenge {
	switch state.Step {
	case methods.ChallengeTOTP:
		return methods.Challenge{Type: methods.ChallengeTOTP, Username: state.Username, Methods: secondFactors(facts.Enrolled), Factors: factorChoices(offeredSecondFactors(facts, state))}
	case methods.ChallengeRecovery:
		return methods.Challenge{Type: methods.ChallengeRecovery, Username: state.Username, Factors: factorChoices(offeredSecondFactors(facts, state))}
	case stepRecoveryCodes:
		return methods.Challenge{Type: methods.ChallengeTOTPEnroll, Username: state.Username}
	case methods.ChallengeFactor:
		return factorStepChallenge(state, facts)
	}
	return methods.Challenge{Type: state.Step, Username: state.Username}
}

// factorStepChallenge is the wait of a sign-in, or the second factor step with
// or without a wait. A sign-in wait shows nothing of the user.
func factorStepChallenge(state iamv1.LoginState, facts Facts) methods.Challenge {
	challenge := methods.Challenge{Type: methods.ChallengeFactor, Username: state.Username}
	if state.Factor != nil {
		challenge.Factor = factorChallenge(*state.Factor, facts)
	}
	if len(state.Required) == 0 {
		return challenge
	}
	for _, method := range []string{iamv1.MethodTOTP, iamv1.MethodRecovery} {
		if slices.Contains(facts.Enrolled, method) {
			challenge.Methods = append(challenge.Methods, method)
		}
	}
	challenge.Factors = factorChoices(offeredSecondFactors(facts, state))
	return challenge
}

func recoveryCodesStep(state iamv1.LoginState) Step {
	return Step{
		State:     at(state, stepRecoveryCodes),
		Challenge: methods.Challenge{Type: methods.ChallengeTOTPEnroll, Username: state.Username},
	}
}

func confirmDevice(state iamv1.LoginState, device iamv1.DeviceRequest) Step {
	return Step{
		State: state,
		Challenge: methods.Challenge{
			Type:   methods.ChallengeDeviceConfirm,
			Device: &methods.DeviceChallenge{ClientID: device.Spec.ClientID, Scopes: slices.Clone(device.Spec.Scopes)},
		},
	}
}

func providersStep(facts Facts, code string) Step {
	return Step{
		State:     iamv1.LoginState{Step: methods.ChallengeProviders, Error: code},
		Challenge: methods.Challenge{Type: methods.ChallengeProviders, Providers: providerChoices(facts.Providers), Error: challengeError(code)},
	}
}

func primaryDone(state iamv1.LoginState, method string, required []string) iamv1.LoginState {
	return iamv1.LoginState{
		Step:              state.Step,
		Username:          state.Username,
		Provider:          state.Provider,
		Primary:           state.Primary,
		PrimaryCredential: state.PrimaryCredential,
		Completed:         []string{method},
		Required:          required,
		CSRFHash:          state.CSRFHash,
		Failures:          state.Failures,
	}
}

func factorDone(state iamv1.LoginState, method string) iamv1.LoginState {
	done := at(state, state.Step)
	done.Completed = append(slices.Clone(state.Completed), method)
	done.Required = slices.Clone(state.Required[1:])
	return done
}

func at(state iamv1.LoginState, step string) iamv1.LoginState {
	return iamv1.LoginState{
		Step:              step,
		Username:          state.Username,
		Provider:          state.Provider,
		Primary:           state.Primary,
		PrimaryCredential: state.PrimaryCredential,
		Completed:         slices.Clone(state.Completed),
		Required:          slices.Clone(state.Required),
		CSRFHash:          state.CSRFHash,
		Failures:          state.Failures,
	}
}

func primaryFor(facts Facts) (string, string) {
	switch {
	case facts.User != nil && slices.ContainsFunc(facts.Providers, enabledProvider(facts.User.Spec.Source, iamv1.MethodLDAP)):
		return iamv1.MethodLDAP, facts.User.Spec.Source
	case facts.User == nil && len(facts.LDAPProviders) > 0:
		return iamv1.MethodLDAP, facts.LDAPProviders[0]
	}
	return iamv1.MethodPassword, ""
}

func enabledProvider(name, kind string) func(iamv1.IdentityProvider) bool {
	return func(provider iamv1.IdentityProvider) bool {
		return provider.Name == name && provider.Spec.Type == kind && !provider.Spec.Disabled
	}
}

func providerChoices(providers []iamv1.IdentityProvider) []methods.ProviderChoice {
	var choices []methods.ProviderChoice
	for _, provider := range providers {
		if enabledProvider(provider.Name, iamv1.MethodOIDC)(provider) {
			choices = append(choices, methods.ProviderChoice{Name: provider.Name, DisplayName: displayName(provider), Type: provider.Spec.Type})
		}
	}
	return choices
}

func factorChoices(providers []iamv1.FactorProvider) []methods.FactorChoice {
	var choices []methods.FactorChoice
	for _, provider := range providers {
		choices = append(choices, methods.FactorChoice{Name: provider.Name, DisplayName: provider.Spec.DisplayName})
	}
	return choices
}

func factorChallenge(wait iamv1.LoginFactor, facts Facts) *methods.FactorChallenge {
	challenge := &methods.FactorChallenge{Name: wait.Method, DisplayName: wait.Method, Code: wait.Code, ExpiresAt: wait.ExpiresAt.Time}
	if provider, found := factorProvider(slices.Concat(facts.Factors, facts.SecondFactors), wait.Method); found {
		challenge.DisplayName = provider.Spec.DisplayName
	}
	return challenge
}

func factorProvider(providers []iamv1.FactorProvider, name string) (iamv1.FactorProvider, bool) {
	index := slices.IndexFunc(providers, func(provider iamv1.FactorProvider) bool { return provider.Name == name })
	if index < 0 {
		return iamv1.FactorProvider{}, false
	}
	return providers[index], true
}

func displayName(provider iamv1.IdentityProvider) string {
	if provider.Spec.DisplayName != "" {
		return provider.Spec.DisplayName
	}
	return provider.Name
}

func secondFactors(enrolled []string) []string {
	if slices.Contains(enrolled, iamv1.MethodRecovery) {
		return []string{iamv1.MethodTOTP, iamv1.MethodRecovery}
	}
	return []string{iamv1.MethodTOTP}
}

func isGuessStep(step string) bool {
	return step == methods.ChallengeTOTP || step == methods.ChallengeRecovery
}

func isSecondFactor(facts Facts, state iamv1.LoginState, method string) bool {
	if method == iamv1.MethodTOTP || method == iamv1.MethodRecovery {
		return true
	}
	_, offered := factorProvider(offeredSecondFactors(facts, state), method)
	return offered
}

func challengeError(code string) *methods.ChallengeError {
	if code == "" {
		return nil
	}
	return &methods.ChallengeError{Code: code}
}
