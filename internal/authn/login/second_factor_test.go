package login

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"net/http"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/factor"
	"github.com/cloudyfolks-io/bedrock/internal/authn/factor/factortest"
	"github.com/cloudyfolks-io/bedrock/internal/authn/methods"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// newSecondFactor gives alice, a member of ops, the provider sax as a second
// factor.
func newSecondFactor(t *testing.T) outsideLogin {
	t.Helper()
	h := newHarness(t, methods.NewRateLimiter(100, time.Minute))
	user := createLocalUser(t, h.client, "alice")
	provider := factortest.Provider("sax", "ops")
	provider.Spec.Uses = []string{iamv1.FactorUseSignIn, iamv1.FactorUseSecondFactor}
	create(t, h.client,
		&iamv1.OAuthClient{ObjectMeta: metav1.ObjectMeta{Name: "bedrock-console", Namespace: release.SystemNamespace}, Spec: consoleClientSpec()},
		&iamv1.Group{ObjectMeta: metav1.ObjectMeta{Name: "ops", Namespace: release.SystemNamespace}, Spec: iamv1.GroupSpec{Members: []string{"alice"}}},
		provider,
	)
	return outsideLogin{harness: h, user: user, credential: createSecondCredential(t, h.client, user, "sax")}
}

func createSecondCredential(t *testing.T, c client.Client, user *iamv1.User, method string) *iamv1.Credential {
	t.Helper()
	credential := &iamv1.Credential{
		ObjectMeta: metav1.ObjectMeta{
			Name: iamv1.CredentialName(user.Name, method), Namespace: release.SystemNamespace,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: iamv1.GroupVersion.String(), Kind: "User", Name: user.Name, UID: user.UID}},
		},
		Spec: iamv1.CredentialSpec{UserRef: user.Name, Method: method, SecondFactor: true},
	}
	create(t, c, credential)
	now := metav1.Now()
	credential.Status.EnrolledAt = &now
	if err := c.Status().Update(context.Background(), credential); err != nil {
		t.Fatal(err)
	}
	return credential
}

func enrollRecoveryFor(t *testing.T, c client.Client, user iamv1.User) []string {
	t.Helper()
	enrollment, err := methods.NewRecovery(c, rand.Reader).Enroll(context.Background(), user, methods.Answer{})
	if err != nil {
		t.Fatal(err)
	}
	return enrollment.RecoveryCodes
}

func totpSeed(t *testing.T, encoded string) []byte {
	t.Helper()
	seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	return seed
}

// password signs alice in up to the second factor.
func (l outsideLogin) password(t *testing.T) (*http.Client, string, methods.Challenge) {
	t.Helper()
	browser, id, first := l.console(t)
	password := answerWith(t, l.harness, browser, first.CSRF, methods.Answer{Type: methods.ChallengeUsername, Username: "alice"})
	return browser, id, answerWith(t, l.harness, browser, password.CSRF, methods.Answer{Type: methods.ChallengePassword, Password: testPassword})
}

func offeredNames(challenge methods.Challenge) []string {
	var names []string
	for _, choice := range challenge.Factors {
		names = append(names, choice.Name)
	}
	return names
}

var secondStart = factorStart("sax", "")

func TestAnOutsideFactorAloneIsAskedAfterThePassword(t *testing.T) {
	l := newSecondFactor(t)
	browser, id, second := l.password(t)
	if second.Type != methods.ChallengeFactor || second.Factor != nil || !slices.Equal(offeredNames(second), []string{"sax"}) || len(second.Methods) != 0 || l.sessions(t) != 0 {
		t.Fatalf("second factor %+v", second)
	}
	reloaded := challengeOf(t, get(t, browser, l.server.URL+"/api/v1/login/challenge"))
	if reloaded.Type != methods.ChallengeFactor || reloaded.Factor != nil {
		t.Fatalf("reloaded %+v", reloaded)
	}
	waiting := l.factor(t, browser, reloaded.CSRF, secondStart)
	if waiting.Type != methods.ChallengeFactor || waiting.Factor == nil || waiting.Factor.DisplayName != "Phone sax" || waiting.Error != nil {
		t.Fatalf("waiting %+v", waiting)
	}
	asked := l.addon.Challenges()
	if len(asked) != 1 || asked[0].Request.Subject != string(l.credential.UID) || asked[0].Request.Use != iamv1.FactorUseSecondFactor || asked[0].Request.Code != waiting.Factor.Code {
		t.Fatalf("challenges %+v", asked)
	}
	if pending := l.factor(t, browser, waiting.CSRF, factorCheck); pending.CSRF != waiting.CSRF || pending.Error != nil {
		t.Fatalf("pending %+v", pending)
	}
	l.addon.Decide(factor.StateApproved)
	done := l.factor(t, browser, waiting.CSRF, factorCheck)
	status := storedRequest(t, l.client, id).Status
	if done.Type != methods.ChallengeDone || l.sessions(t) != 1 || !slices.Contains(status.AMR, "sax") || !slices.Contains(status.AMR, "pwd") {
		t.Fatalf("done %+v, status %+v", done, status)
	}
	if !slices.Equal(status.Login.Completed, []string{iamv1.MethodPassword, "sax"}) || status.Login.PrimaryCredential != "" || status.Login.Factor != nil {
		t.Fatalf("login %+v", status.Login)
	}
}

func TestSwitchingBetweenTOTPTheOutsideFactorAndRecovery(t *testing.T) {
	l := newSecondFactor(t)
	seed := enrollTOTPFor(t, l.client, *l.user)
	enrollRecoveryFor(t, l.client, *l.user)
	browser, _, totp := l.password(t)
	if totp.Type != methods.ChallengeTOTP || !slices.Equal(offeredNames(totp), []string{"sax"}) || !slices.Equal(totp.Methods, []string{iamv1.MethodTOTP, iamv1.MethodRecovery}) {
		t.Fatalf("totp %+v", totp)
	}
	waiting := l.factor(t, browser, totp.CSRF, secondStart)
	if waiting.Type != methods.ChallengeFactor || !slices.Equal(waiting.Methods, []string{iamv1.MethodTOTP, iamv1.MethodRecovery}) {
		t.Fatalf("waiting %+v", waiting)
	}
	recovery := answerWith(t, l.harness, browser, waiting.CSRF, methods.Answer{Type: methods.ChallengeRecovery})
	if recovery.Type != methods.ChallengeRecovery || !slices.Equal(offeredNames(recovery), []string{"sax"}) {
		t.Fatalf("recovery %+v", recovery)
	}
	totp = answerWith(t, l.harness, browser, recovery.CSRF, methods.Answer{Type: methods.ChallengeTOTP})
	if totp.Type != methods.ChallengeTOTP || totp.Error != nil {
		t.Fatalf("back to totp %+v", totp)
	}
	waiting = l.factor(t, browser, totp.CSRF, secondStart)
	totp = l.factor(t, browser, waiting.CSRF, factorCancel)
	if totp.Type != methods.ChallengeTOTP {
		t.Fatalf("after cancel %+v", totp)
	}
	waiting = l.factor(t, browser, totp.CSRF, secondStart)
	done := answerWith(t, l.harness, browser, waiting.CSRF, methods.Answer{Type: methods.ChallengeTOTP, Code: methods.TOTPCode(seed, methods.TOTPStep(time.Now()))})
	if done.Type != methods.ChallengeDone {
		t.Fatalf("totp during the wait: %+v", done)
	}
}

func TestAnAddOnThatIsDownNeverSkipsTheSecondFactor(t *testing.T) {
	l := newSecondFactor(t)
	codes := enrollRecoveryFor(t, l.client, *l.user)
	l.addon.Answer(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	browser, id, second := l.password(t)
	failed := l.factor(t, browser, second.CSRF, secondStart)
	if failed.Type != methods.ChallengeFactor || failed.Factor != nil || errorCode(failed) != errorFactorUnavailable || !slices.Equal(failed.Methods, []string{iamv1.MethodRecovery}) {
		t.Fatalf("start %+v", failed)
	}
	if status := storedRequest(t, l.client, id).Status; status.Done || l.sessions(t) != 0 {
		t.Fatalf("status %+v", status)
	}
	done := answerWith(t, l.harness, browser, failed.CSRF, methods.Answer{Type: methods.ChallengeRecovery, Code: codes[0]})
	if done.Type != methods.ChallengeDone {
		t.Fatalf("recovery %+v", done)
	}
}

func TestAChangedFactorProviderNeverLowersTheRequirement(t *testing.T) {
	change := func(apply func(*iamv1.FactorProvider)) func(*testing.T, outsideLogin) {
		return func(t *testing.T, l outsideLogin) {
			var provider iamv1.FactorProvider
			if err := l.client.Get(context.Background(), objectKey("sax"), &provider); err != nil {
				t.Fatal(err)
			}
			apply(&provider)
			if err := l.client.Update(context.Background(), &provider); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, apply := range map[string]func(*testing.T, outsideLogin){
		"deleted": func(t *testing.T, l outsideLogin) {
			if err := l.client.Delete(context.Background(), factortest.Provider("sax")); err != nil {
				t.Fatal(err)
			}
		},
		"second-factor removed": change(func(p *iamv1.FactorProvider) { p.Spec.Uses = []string{iamv1.FactorUseSignIn} }),
		"groups narrowed":       change(func(p *iamv1.FactorProvider) { p.Spec.Groups = []string{"others"} }),
	} {
		t.Run(name, func(t *testing.T) {
			l := newSecondFactor(t)
			apply(t, l)
			browser, id, second := l.password(t)
			if second.Type != methods.ChallengeFactor || second.Factor != nil || len(second.Factors) != 0 || len(second.Methods) != 0 || second.Enroll != nil {
				t.Fatalf("second factor %+v", second)
			}
			if got := l.factor(t, browser, second.CSRF, secondStart); errorCode(got) != errorFactorUnavailable || got.Factor != nil {
				t.Fatalf("start %+v", got)
			} else {
				second = got
			}
			for _, given := range []methods.Answer{{Type: methods.ChallengeTOTPEnroll, Code: "000000"}, {Type: methods.ChallengeTOTP, Code: "000000"}} {
				resp := send(t, browser, http.MethodPost, l.server.URL+"/api/v1/login/answer", second.CSRF, given, nil)
				if code := errorOf(t, resp, http.StatusBadRequest); code != "unexpected_answer" {
					t.Fatalf("%s: %q", given.Type, code)
				}
			}
			if storedRequest(t, l.client, id).Status.Done || l.sessions(t) != 0 || l.addon.Calls() != 0 {
				t.Fatal("the second factor was skipped")
			}
		})
	}
}

func TestTOTPEnrollmentEndsWhenAnOutsideFactorAppears(t *testing.T) {
	for name, reload := range map[string]bool{"on the code": false, "on a reload": true} {
		t.Run(name, func(t *testing.T) {
			l := newSecondFactor(t)
			if err := l.client.Delete(context.Background(), l.credential.DeepCopy()); err != nil {
				t.Fatal(err)
			}
			create(t, l.client, &iamv1.Group{
				ObjectMeta: metav1.ObjectMeta{Name: "careful", Namespace: release.SystemNamespace},
				Spec:       iamv1.GroupSpec{Members: []string{"alice"}, RequireSecondFactor: true},
			})
			browser, _, enroll := l.password(t)
			if enroll.Type != methods.ChallengeTOTPEnroll || enroll.Enroll == nil {
				t.Fatalf("enroll %+v", enroll)
			}
			createSecondCredential(t, l.client, l.user, "sax")
			var got methods.Challenge
			if reload {
				got = challengeOf(t, get(t, browser, l.server.URL+"/api/v1/login/challenge"))
			} else {
				code := methods.TOTPCode(totpSeed(t, enroll.Enroll.Secret), methods.TOTPStep(time.Now()))
				got = answerWith(t, l.harness, browser, enroll.CSRF, methods.Answer{Type: methods.ChallengeTOTPEnroll, Code: code})
			}
			if got.Type != methods.ChallengeFactor || got.Enroll != nil || l.sessions(t) != 0 {
				t.Fatalf("got %+v", got)
			}
			var totp iamv1.Credential
			if err := l.client.Get(context.Background(), objectKey(iamv1.CredentialName("alice", iamv1.MethodTOTP)), &totp); err != nil || totp.Status.EnrolledAt != nil {
				t.Fatalf("totp %+v, %v", totp.Status, err)
			}
		})
	}
}

func TestAPendingTOTPIsNotConfirmedOnTheFactorStep(t *testing.T) {
	l := newSecondFactor(t)
	totp := methods.NewTOTP(l.client, rand.Reader, func(context.Context) (string, error) { return "https://sso.example.test", nil })
	enrollment, err := totp.Enroll(context.Background(), *l.user, methods.Answer{})
	if err != nil {
		t.Fatal(err)
	}
	browser, _, second := l.password(t)
	code := methods.TOTPCode(totpSeed(t, enrollment.TOTP.Secret), methods.TOTPStep(time.Now()))
	resp := send(t, browser, http.MethodPost, l.server.URL+"/api/v1/login/answer", second.CSRF, methods.Answer{Type: methods.ChallengeTOTP, Code: code}, nil)
	if got := errorOf(t, resp, http.StatusBadRequest); got != "unexpected_answer" || l.sessions(t) != 0 {
		t.Fatalf("totp on the factor step: %q", got)
	}
}

func TestOnlyASecondFactorTakesCodes(t *testing.T) {
	l := newSecondFactor(t)
	codes := enrollRecoveryFor(t, l.client, *l.user)
	browser, _, waiting := l.wait(t)
	for _, given := range []methods.Answer{{Type: methods.ChallengeRecovery, Code: codes[0]}, {Type: methods.ChallengeRecovery}, {Type: methods.ChallengeTOTP}} {
		resp := send(t, browser, http.MethodPost, l.server.URL+"/api/v1/login/answer", waiting.CSRF, given, nil)
		if code := errorOf(t, resp, http.StatusBadRequest); code != "unexpected_answer" {
			t.Fatalf("%+v during a sign-in wait: %q", given, code)
		}
	}
	browser, _, second := l.password(t)
	resp := l.factorResponse(t, browser, second.CSRF, factorStart("sax", "alice"))
	if code := errorOf(t, resp, http.StatusBadRequest); code != "unexpected_answer" {
		t.Fatalf("a start with a username: %q", code)
	}
}

func TestFiveWrongRecoveryCodesOnTheFactorStepEndTheSignIn(t *testing.T) {
	l := newSecondFactor(t)
	enrollRecoveryFor(t, l.client, *l.user)
	browser, _, challenge := l.password(t)
	for range maxSecondFactorGuesses {
		challenge = answerWith(t, l.harness, browser, challenge.CSRF, methods.Answer{Type: methods.ChallengeRecovery, Code: "aaaaa-bbbbb"})
	}
	if challenge.Type != methods.ChallengeErrorType || errorCode(challenge) != errorExpired {
		t.Fatalf("challenge %+v", challenge)
	}
}

func TestASecondFactorIsCheckedAgainAfterTheApproval(t *testing.T) {
	for name, apply := range map[string]func(*testing.T, outsideLogin){
		"credential replaced": func(t *testing.T, l outsideLogin) {
			if err := l.client.Delete(context.Background(), l.credential.DeepCopy()); err != nil {
				t.Fatal(err)
			}
			createSecondCredential(t, l.client, l.user, "sax")
		},
		"removed from the group": func(t *testing.T, l outsideLogin) {
			group := &iamv1.Group{ObjectMeta: metav1.ObjectMeta{Name: "ops", Namespace: release.SystemNamespace}}
			if err := l.client.Get(context.Background(), client.ObjectKeyFromObject(group), group); err != nil {
				t.Fatal(err)
			}
			group.Spec.Members = nil
			if err := l.client.Update(context.Background(), group); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newSecondFactor(t)
			browser, _, second := l.password(t)
			waiting := l.factor(t, browser, second.CSRF, secondStart)
			l.addon.Decide(factor.StateApproved)
			apply(t, l)
			got := l.factor(t, browser, waiting.CSRF, factorCheck)
			if errorCode(got) != errorMethodRevoked || l.sessions(t) != 0 {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

func TestADeniedSecondFactorEndsTheSignIn(t *testing.T) {
	l := newSecondFactor(t)
	browser, _, second := l.password(t)
	waiting := l.factor(t, browser, second.CSRF, secondStart)
	l.addon.Decide(factor.StateDenied)
	if got := l.factor(t, browser, waiting.CSRF, factorCheck); errorCode(got) != errorDenied || l.sessions(t) != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestSignInStartsDoNotSpendTheSecondFactor(t *testing.T) {
	l := newSecondFactor(t)
	for attempt := range 11 {
		browser, _, first := l.console(t)
		got := l.factor(t, browser, first.CSRF, factorStart("sax", "alice"))
		if attempt == 10 && errorCode(got) != methods.FailureRateLimited {
			t.Fatalf("start %d: %+v", attempt, got)
		}
	}
	browser, _, second := l.password(t)
	if got := l.factor(t, browser, second.CSRF, secondStart); got.Factor == nil || got.Error != nil {
		t.Fatalf("second factor %+v", got)
	}
}

func TestTheMethodOfTheSignInIsNotItsSecondFactor(t *testing.T) {
	l := newSecondFactor(t)
	browser, id, waiting := l.wait(t)
	l.addon.Decide(factor.StateApproved)
	if done := l.factor(t, browser, waiting.CSRF, factorCheck); done.Type != methods.ChallengeDone {
		t.Fatalf("done %+v", done)
	}
	if login := storedRequest(t, l.client, id).Status.Login; len(login.Required) != 0 {
		t.Fatalf("login %+v", login)
	}

	other := factortest.Provider("duo")
	other.Spec.Uses = []string{iamv1.FactorUseSecondFactor}
	create(t, l.client, other)
	duo := createSecondCredential(t, l.client, l.user, "duo")
	browser, id, waiting = l.wait(t)
	l.addon.Decide(factor.StateApproved)
	second := l.factor(t, browser, waiting.CSRF, factorCheck)
	if second.Type != methods.ChallengeFactor || second.Factor != nil || !slices.Equal(offeredNames(second), []string{"duo"}) {
		t.Fatalf("second %+v", second)
	}
	if got := l.factor(t, browser, second.CSRF, secondStart); errorCode(got) != errorFactorUnavailable {
		t.Fatalf("the primary again: %+v", got)
	}
	waiting = l.factor(t, browser, second.CSRF, factorStart("duo", ""))
	asked := l.addon.Challenges()
	if last := asked[len(asked)-1].Request; last.Subject != string(duo.UID) || last.Use != iamv1.FactorUseSecondFactor {
		t.Fatalf("challenge %+v", last)
	}
	l.addon.Decide(factor.StateApproved)
	done := l.factor(t, browser, waiting.CSRF, factorCheck)
	login := storedRequest(t, l.client, id).Status.Login
	if done.Type != methods.ChallengeDone || login.PrimaryCredential != string(l.credential.UID) || login.Primary != "sax" {
		t.Fatalf("done %+v, login %+v", done, login)
	}
}

func TestADeviceSignInTakesAnOutsideSecondFactor(t *testing.T) {
	l := newSecondFactor(t)
	if err := l.store.StoreDeviceAuthorization(context.Background(), "bedrock-cli", "device-code", "BCDFGHJK", time.Now().Add(10*time.Minute), []string{"openid"}); err != nil {
		t.Fatal(err)
	}
	device := deviceLoginUntilConfirm(t, l.harness, "BCDF-GHJK")
	if device.challenge.Type != methods.ChallengeFactor || !slices.Equal(offeredNames(device.challenge), []string{"sax"}) {
		t.Fatalf("second factor %+v", device.challenge)
	}
	waiting := l.factor(t, device.browser, device.challenge.CSRF, secondStart)
	l.addon.Decide(factor.StateApproved)
	if confirm := l.factor(t, device.browser, waiting.CSRF, factorCheck); confirm.Type != methods.ChallengeDeviceConfirm {
		t.Fatalf("confirm %+v", confirm)
	}
}
