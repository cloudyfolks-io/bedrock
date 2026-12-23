package login

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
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

type outsideLogin struct {
	harness
	user       *iamv1.User
	credential *iamv1.Credential
}

func newOutsideLogin(t *testing.T) outsideLogin {
	t.Helper()
	return outsideLoginOf(t, newHarness(t, methods.NewRateLimiter(10, time.Minute)), "sax")
}

// outsideLoginOf gives alice, a member of ops, the method of a new provider.
func outsideLoginOf(t *testing.T, h harness, method string) outsideLogin {
	t.Helper()
	user := createLocalUser(t, h.client, "alice")
	create(t, h.client,
		&iamv1.OAuthClient{ObjectMeta: metav1.ObjectMeta{Name: "bedrock-console", Namespace: release.SystemNamespace}, Spec: consoleClientSpec()},
		&iamv1.Group{ObjectMeta: metav1.ObjectMeta{Name: "ops", Namespace: release.SystemNamespace}, Spec: iamv1.GroupSpec{Members: []string{"alice"}}},
		factortest.Provider(method, "ops"),
	)
	return outsideLogin{harness: h, user: user, credential: createOutsideCredential(t, h.client, user, method, true)}
}

func createOutsideCredential(t *testing.T, c client.Client, user *iamv1.User, method string, enrolled bool) *iamv1.Credential {
	t.Helper()
	credential := &iamv1.Credential{
		ObjectMeta: metav1.ObjectMeta{
			Name: iamv1.CredentialName(user.Name, method), Namespace: release.SystemNamespace,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: iamv1.GroupVersion.String(), Kind: "User", Name: user.Name, UID: user.UID}},
		},
		Spec: iamv1.CredentialSpec{UserRef: user.Name, Method: method},
	}
	create(t, c, credential)
	if enrolled {
		now := metav1.Now()
		credential.Status.EnrolledAt = &now
		if err := c.Status().Update(context.Background(), credential); err != nil {
			t.Fatal(err)
		}
	}
	return credential
}

var requestNumber = regexp.MustCompile(`[^a-z0-9]`)

// console starts a sign-in of the console in a new browser.
func (l outsideLogin) console(t *testing.T, change ...func(*iamv1.AuthRequestSpec)) (*http.Client, string, methods.Challenge) {
	t.Helper()
	spec := consoleRequestSpec()
	spec.ExpiresAt = metav1.NewTime(time.Now().Add(30 * time.Minute))
	for _, apply := range change {
		apply(&spec)
	}
	name := requestNumber.ReplaceAllString(strings.ToLower(t.Name()), "")
	request := &iamv1.AuthRequest{ObjectMeta: metav1.ObjectMeta{GenerateName: name[:min(len(name), 20)], Namespace: release.SystemNamespace}, Spec: spec}
	create(t, l.client, request)
	browser := newBrowser(t, l.server)
	first := challengeOf(t, send(t, browser, http.MethodPost, l.server.URL+"/api/v1/login/start", "", map[string]string{"authRequest": request.Name}, nil))
	return browser, request.Name, first
}

func (l outsideLogin) factorResponse(t *testing.T, browser *http.Client, csrf string, given methods.Answer, header ...http.Header) *http.Response {
	t.Helper()
	var extra http.Header
	if len(header) > 0 {
		extra = header[0]
	}
	return send(t, browser, http.MethodPost, l.server.URL+"/api/v1/login/factor", csrf, given, extra)
}

func (l outsideLogin) factor(t *testing.T, browser *http.Client, csrf string, given methods.Answer) methods.Challenge {
	t.Helper()
	return challengeOf(t, l.factorResponse(t, browser, csrf, given))
}

func factorStart(method, username string) methods.Answer {
	return methods.Answer{Type: AnswerFactorStart, Method: method, Username: username}
}

var (
	factorCheck  = methods.Answer{Type: methods.ChallengeFactor}
	factorCancel = methods.Answer{Type: AnswerFactorCancel}
)

// wait starts the wait for alice and returns its browser, request and challenge.
func (l outsideLogin) wait(t *testing.T) (*http.Client, string, methods.Challenge) {
	t.Helper()
	browser, id, first := l.console(t)
	waiting := l.factor(t, browser, first.CSRF, factorStart("sax", "alice"))
	if waiting.Type != methods.ChallengeFactor || waiting.Factor == nil || waiting.Error != nil {
		t.Fatalf("waiting %+v", waiting)
	}
	return browser, id, waiting
}

func (l outsideLogin) sessions(t *testing.T) int {
	t.Helper()
	var list iamv1.SessionList
	if err := l.client.List(context.Background(), &list, client.InNamespace(release.SystemNamespace)); err != nil {
		t.Fatal(err)
	}
	return len(list.Items)
}

func errorCode(challenge methods.Challenge) string {
	if challenge.Error == nil {
		return ""
	}
	return challenge.Error.Code
}

func TestOutsideSignInEndsAsTheBuiltIn(t *testing.T) {
	l := newOutsideLogin(t)
	browser, id, first := l.console(t)
	if want := []methods.FactorChoice{{Name: "sax", DisplayName: "Phone sax"}}; len(first.SignInMethods) != 1 || first.SignInMethods[0] != want[0] {
		t.Fatalf("username challenge %+v", first)
	}
	resp := l.factorResponse(t, browser, first.CSRF, factorStart("sax", " Alice "))
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s %v", resp.StatusCode, body, err)
	}
	var waiting methods.Challenge
	if err := json.Unmarshal(body, &waiting); err != nil {
		t.Fatal(err)
	}
	challenges := l.addon.Challenges()
	if len(challenges) != 1 {
		t.Fatalf("challenges %+v", challenges)
	}
	asked := challenges[0]
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(asked.ID) || strings.Contains(string(body), asked.ID) {
		t.Fatalf("id %q in %s", asked.ID, body)
	}
	if asked.Request.Subject != string(l.credential.UID) || asked.Request.Use != iamv1.FactorUseSignIn {
		t.Fatalf("request %+v", asked.Request)
	}
	if waiting.Type != methods.ChallengeFactor || waiting.Factor == nil || waiting.Factor.Name != "sax" || waiting.Factor.DisplayName != "Phone sax" ||
		!regexp.MustCompile(`^[0-9]{4}$`).MatchString(waiting.Factor.Code) || waiting.Factor.Code != asked.Request.Code {
		t.Fatalf("waiting %+v", waiting)
	}
	if left := time.Until(waiting.Factor.ExpiresAt); left <= time.Minute || left > 2*time.Minute {
		t.Fatalf("expires in %s", left)
	}
	pending := l.factor(t, browser, waiting.CSRF, factorCheck)
	if pending.Type != methods.ChallengeFactor || pending.CSRF != waiting.CSRF || *pending.Factor != *waiting.Factor || pending.Error != nil {
		t.Fatalf("pending %+v", pending)
	}
	reloaded := challengeOf(t, get(t, browser, l.server.URL+"/api/v1/login/challenge"))
	if reloaded.Type != methods.ChallengeFactor || *reloaded.Factor != *waiting.Factor || len(l.addon.Challenges()) != 1 {
		t.Fatalf("reloaded %+v", reloaded)
	}
	l.addon.Decide(factor.StateApproved)
	approved := l.factorResponse(t, browser, reloaded.CSRF, factorCheck)
	done := challengeOf(t, approved)
	if done.Type != methods.ChallengeDone || done.Redirect != "/oauth/v2/authorize/callback?id="+id || cookieNamed(approved.Cookies(), CookieSession) == nil {
		t.Fatalf("done %+v", done)
	}
	status := storedRequest(t, l.client, id).Status
	if !status.Done || status.Subject != "alice" || len(status.AMR) != 1 || status.AMR[0] != "sax" {
		t.Fatalf("status %+v", status)
	}
	if status.Login.Primary != "sax" || status.Login.PrimaryCredential != string(l.credential.UID) || status.Login.Factor != nil {
		t.Fatalf("login %+v", status.Login)
	}
	// The done sign-in cleared the login cookie.
	if code := errorOf(t, l.factorResponse(t, browser, reloaded.CSRF, factorCheck), http.StatusUnauthorized); code != "no_login" || l.sessions(t) != 1 {
		t.Fatalf("a replay: %q", code)
	}
}

func TestOutsideSignInStillAsksForTOTP(t *testing.T) {
	l := newOutsideLogin(t)
	seed := enrollTOTPFor(t, l.client, *l.user)
	browser, id, waiting := l.wait(t)
	l.addon.Decide(factor.StateApproved)
	totp := l.factor(t, browser, waiting.CSRF, factorCheck)
	if totp.Type != methods.ChallengeTOTP || l.sessions(t) != 0 {
		t.Fatalf("totp %+v", totp)
	}
	if code := errorOf(t, l.factorResponse(t, browser, totp.CSRF, factorCheck), http.StatusBadRequest); code != "unexpected_answer" {
		t.Fatalf("a check after the approval: %q", code)
	}
	wrong := answerWith(t, l.harness, browser, totp.CSRF, methods.Answer{Type: methods.ChallengeTOTP, Code: "000000"})
	done := answerWith(t, l.harness, browser, wrong.CSRF, methods.Answer{Type: methods.ChallengeTOTP, Code: methods.TOTPCode(seed, methods.TOTPStep(time.Now()))})
	login := storedRequest(t, l.client, id).Status.Login
	if done.Type != methods.ChallengeDone || login.PrimaryCredential != string(l.credential.UID) {
		t.Fatalf("done %+v, login %+v", done, login)
	}
}

func TestOutsideSignInEnrollsTOTPWhenPolicyAsks(t *testing.T) {
	l := newOutsideLogin(t)
	create(t, l.client, &iamv1.Group{
		ObjectMeta: metav1.ObjectMeta{Name: "careful", Namespace: release.SystemNamespace},
		Spec:       iamv1.GroupSpec{Members: []string{"alice"}, RequireSecondFactor: true},
	})
	browser, _, waiting := l.wait(t)
	l.addon.Decide(factor.StateApproved)
	enroll := l.factor(t, browser, waiting.CSRF, factorCheck)
	if enroll.Type != methods.ChallengeTOTPEnroll || enroll.Enroll == nil || l.sessions(t) != 0 {
		t.Fatalf("enroll %+v", enroll)
	}
}

func TestOutsideSignInFailures(t *testing.T) {
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
	}
	for _, tc := range []struct {
		name    string
		break_  func(*factortest.Addon)
		step    string
		code    string
		unmoved bool
	}{
		{name: "denied", break_: func(a *factortest.Addon) { a.Decide(factor.StateDenied) }, step: methods.ChallengeErrorType, code: "denied"},
		{name: "unknown challenge", break_: func(a *factortest.Addon) { a.Answer(status(http.StatusNotFound)) }, step: methods.ChallengeErrorType, code: errorExpired},
		{name: "server error", break_: func(a *factortest.Addon) { a.Answer(status(http.StatusInternalServerError)) }, unmoved: true},
		{name: "bad json", break_: func(a *factortest.Addon) {
			a.Answer(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "{") })
		}, unmoved: true},
		{name: "another subject", break_: func(a *factortest.Addon) {
			a.Answer(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"subject":"another","state":"approved"}`)
			})
		}, unmoved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newOutsideLogin(t)
			browser, id, waiting := l.wait(t)
			before := storedRequest(t, l.client, id)
			tc.break_(l.addon)
			got := l.factor(t, browser, waiting.CSRF, factorCheck)
			after := storedRequest(t, l.client, id)
			if after.Status.Done || after.Status.Subject != "" || l.sessions(t) != 0 {
				t.Fatalf("signed in: %+v", after.Status)
			}
			if !tc.unmoved {
				if got.Type != tc.step || errorCode(got) != tc.code {
					t.Fatalf("got %+v", got)
				}
				return
			}
			if got.Type != methods.ChallengeFactor || errorCode(got) != "factor_unavailable" || got.CSRF != waiting.CSRF || after.ResourceVersion != before.ResourceVersion {
				t.Fatalf("got %+v", got)
			}
			l.addon.Answer(nil)
			l.addon.Decide(factor.StateApproved)
			if done := l.factor(t, browser, got.CSRF, factorCheck); done.Type != methods.ChallengeDone {
				t.Fatalf("after the add-on is back: %+v", done)
			}
		})
	}
}

func TestOutsideSignInStaysOnTheUsernameStepWhenTheAddOnCannotStart(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer http.HandlerFunc
	}{
		{"unknown subject", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }},
		{"hung", func(_ http.ResponseWriter, r *http.Request) {
			// The body is read so that the server sees the client leave.
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newOutsideLogin(t)
			l.addon.Answer(tc.answer)
			browser, id, first := l.console(t)
			got := l.factor(t, browser, first.CSRF, factorStart("sax", "alice"))
			if got.Type != methods.ChallengeUsername || errorCode(got) != "factor_unavailable" || got.CSRF == first.CSRF || len(got.SignInMethods) != 1 {
				t.Fatalf("got %+v", got)
			}
			if login := storedRequest(t, l.client, id).Status.Login; login.Step != methods.ChallengeUsername || login.Factor != nil || login.Username != "" {
				t.Fatalf("login %+v", login)
			}
			password := answerWith(t, l.harness, browser, got.CSRF, methods.Answer{Type: methods.ChallengeUsername, Username: "alice"})
			done := answerWith(t, l.harness, browser, password.CSRF, methods.Answer{Type: methods.ChallengePassword, Password: testPassword})
			if done.Type != methods.ChallengeDone {
				t.Fatalf("password sign-in: %+v", done)
			}
		})
	}
}

func TestOutsideSignInEndsAtItsDeadline(t *testing.T) {
	t.Run("of bedrock", func(t *testing.T) {
		l := newOutsideLogin(t)
		browser, _, waiting := l.wait(t)
		l.addon.Decide(factor.StateApproved)
		l.offset.Store(int64(2*time.Minute + time.Second))
		if got := l.factor(t, browser, waiting.CSRF, factorCheck); errorCode(got) != errorExpired || l.sessions(t) != 0 {
			t.Fatalf("got %+v", got)
		}
	})
}

// An add-on that drops a challenge early must not show it: only a name that can
// use the method reaches the add-on.
func TestTheAddOnExpiryDoesNotTellWhoCanUseTheMethod(t *testing.T) {
	l := newOutsideLogin(t)
	l.addon.ExpireAt(time.Now().Add(30 * time.Second))
	for _, name := range []string{"alice", "nobody"} {
		browser, _, first := l.console(t)
		waiting := l.factor(t, browser, first.CSRF, factorStart("sax", name))
		if waiting.Factor == nil || time.Until(waiting.Factor.ExpiresAt) <= 2*time.Minute-10*time.Second {
			t.Fatalf("%s: %+v", name, waiting.Factor)
		}
	}
}

// Anybody can make an add-on busy for a name by starting often. The answer must
// not tell that the name can use the method.
func TestABusyAddOnDoesNotTellWhoCanUseTheMethod(t *testing.T) {
	l := newOutsideLogin(t)
	l.addon.Answer(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) })
	for _, name := range []string{"alice", "nobody"} {
		browser, id, first := l.console(t)
		waiting := l.factor(t, browser, first.CSRF, factorStart("sax", name))
		if waiting.Type != methods.ChallengeFactor || waiting.Error != nil || waiting.Factor == nil {
			t.Fatalf("%s waiting: %+v", name, waiting)
		}
		if wait := storedRequest(t, l.client, id).Status.Login.Factor; wait == nil || wait.Challenge != "" || wait.Subject != "" {
			t.Fatalf("%s stored: %+v", name, wait)
		}
		checked := l.factor(t, browser, waiting.CSRF, factorCheck)
		if checked.Type != methods.ChallengeFactor || checked.Error != nil || checked.CSRF != waiting.CSRF {
			t.Fatalf("%s checked: %+v", name, checked)
		}
	}
	if calls := l.addon.Calls(); calls != 1 || l.sessions(t) != 0 {
		t.Fatalf("%d calls, %d sessions", calls, l.sessions(t))
	}
}

func TestAWaitCanBeLeftForAnotherMethod(t *testing.T) {
	for name, broken := range map[string]func(*testing.T, outsideLogin){
		"pending": func(*testing.T, outsideLogin) {},
		"add-on fails": func(_ *testing.T, l outsideLogin) {
			l.addon.Answer(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
		},
		"provider deleted": func(t *testing.T, l outsideLogin) {
			if err := l.client.Delete(context.Background(), factortest.Provider("sax")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newOutsideLogin(t)
			browser, id, waiting := l.wait(t)
			broken(t, l)
			calls := l.addon.Calls()
			left := l.factor(t, browser, waiting.CSRF, factorCancel)
			if left.Type != methods.ChallengeUsername || left.Error != nil || left.CSRF == waiting.CSRF || l.addon.Calls() != calls {
				t.Fatalf("left %+v", left)
			}
			if login := storedRequest(t, l.client, id).Status.Login; login.Step != methods.ChallengeUsername || login.Factor != nil || login.Username != "" {
				t.Fatalf("login %+v", login)
			}
			password := answerWith(t, l.harness, browser, left.CSRF, methods.Answer{Type: methods.ChallengeUsername, Username: "alice"})
			done := answerWith(t, l.harness, browser, password.CSRF, methods.Answer{Type: methods.ChallengePassword, Password: testPassword})
			if done.Type != methods.ChallengeDone {
				t.Fatalf("password sign-in: %+v", done)
			}
		})
	}
	t.Run("only while waiting", func(t *testing.T) {
		l := newOutsideLogin(t)
		enrollTOTPFor(t, l.client, *l.user)
		browser, _, first := l.console(t)
		if code := errorOf(t, l.factorResponse(t, browser, first.CSRF, factorCancel), http.StatusBadRequest); code != "unexpected_answer" {
			t.Fatalf("before a start: %q", code)
		}
		waiting := l.factor(t, browser, first.CSRF, factorStart("sax", "alice"))
		resp := send(t, browser, http.MethodPost, l.server.URL+"/api/v1/login/answer", waiting.CSRF, factorCancel, nil)
		if code := errorOf(t, resp, http.StatusBadRequest); code != "unexpected_answer" {
			t.Fatalf("on /answer: %q", code)
		}
		l.addon.Decide(factor.StateApproved)
		totp := l.factor(t, browser, waiting.CSRF, factorCheck)
		if code := errorOf(t, l.factorResponse(t, browser, totp.CSRF, factorCancel), http.StatusBadRequest); code != "unexpected_answer" {
			t.Fatalf("after the approval: %q", code)
		}
	})
}

func TestOutsideSignInChecksAgainAfterTheApproval(t *testing.T) {
	ctx := context.Background()
	update := func(t *testing.T, c client.Client, obj client.Object, change func()) {
		t.Helper()
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			t.Fatal(err)
		}
		change()
		if err := c.Update(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*testing.T, outsideLogin)
	}{
		{"user disabled", func(t *testing.T, l outsideLogin) {
			update(t, l.client, l.user, func() { l.user.Spec.Disabled = true })
		}},
		{"user removed from the group", func(t *testing.T, l outsideLogin) {
			group := &iamv1.Group{ObjectMeta: metav1.ObjectMeta{Name: "ops", Namespace: release.SystemNamespace}}
			update(t, l.client, group, func() { group.Spec.Members = nil })
		}},
		{"credential replaced", func(t *testing.T, l outsideLogin) {
			if err := l.client.Delete(ctx, l.credential); err != nil {
				t.Fatal(err)
			}
			createOutsideCredential(t, l.client, l.user, "sax", true)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newOutsideLogin(t)
			browser, id, waiting := l.wait(t)
			l.addon.Decide(factor.StateApproved)
			tc.change(t, l)
			got := l.factor(t, browser, waiting.CSRF, factorCheck)
			if got.Type != methods.ChallengeErrorType || errorCode(got) != errorMethodRevoked {
				t.Fatalf("got %+v", got)
			}
			if storedRequest(t, l.client, id).Status.Done || l.sessions(t) != 0 {
				t.Fatal("signed in")
			}
		})
	}
	// Without the provider or its use there is nothing to ask.
	for name, change := range map[string]func(*testing.T, outsideLogin){
		"provider deleted": func(t *testing.T, l outsideLogin) {
			if err := l.client.Delete(ctx, factortest.Provider("sax")); err != nil {
				t.Fatal(err)
			}
		},
		"use removed": func(t *testing.T, l outsideLogin) {
			provider := factortest.Provider("sax")
			update(t, l.client, provider, func() { provider.Spec.Uses = []string{iamv1.FactorUseSecondFactor} })
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newOutsideLogin(t)
			browser, _, waiting := l.wait(t)
			l.addon.Decide(factor.StateApproved)
			change(t, l)
			calls := l.addon.Calls()
			got := l.factor(t, browser, waiting.CSRF, factorCheck)
			if errorCode(got) != "factor_unavailable" || l.addon.Calls() != calls || l.sessions(t) != 0 {
				t.Fatalf("got %+v", got)
			}
		})
	}
	t.Run("between totp and the end", func(t *testing.T) {
		l := newOutsideLogin(t)
		seed := enrollTOTPFor(t, l.client, *l.user)
		browser, _, waiting := l.wait(t)
		l.addon.Decide(factor.StateApproved)
		totp := l.factor(t, browser, waiting.CSRF, factorCheck)
		if err := l.client.Delete(ctx, l.credential); err != nil {
			t.Fatal(err)
		}
		got := answerWith(t, l.harness, browser, totp.CSRF, methods.Answer{Type: methods.ChallengeTOTP, Code: methods.TOTPCode(seed, methods.TOTPStep(time.Now()))})
		if errorCode(got) != errorMethodRevoked || l.sessions(t) != 0 {
			t.Fatalf("got %+v", got)
		}
	})
}

func TestParallelChecksSignInOnce(t *testing.T) {
	l := newOutsideLogin(t)
	browser, _, waiting := l.wait(t)
	l.addon.Decide(factor.StateApproved)
	var both sync.WaitGroup
	both.Add(2)
	l.addon.Answer(func(w http.ResponseWriter, r *http.Request) {
		both.Done()
		both.Wait()
		l.addon.Serve(w, r)
	})
	responses := make(chan *http.Response, 2)
	for range 2 {
		go func() { responses <- l.factorResponse(t, browser, waiting.CSRF, factorCheck) }()
	}
	done, refused := 0, 0
	for range 2 {
		resp := <-responses
		if resp.StatusCode == http.StatusForbidden {
			refused++
			continue
		}
		switch got := challengeOf(t, resp); {
		case got.Type == methods.ChallengeDone:
			done++
		case errorCode(got) == errorExpired:
			refused++
		}
	}
	if done != 1 || refused != 1 || l.sessions(t) != 1 {
		t.Fatalf("done %d, refused %d, %d sessions", done, refused, l.sessions(t))
	}
}

func TestOutsideSignInIsForTheConsoleOnly(t *testing.T) {
	l := newOutsideLogin(t)
	for name, change := range map[string]func(*iamv1.AuthRequestSpec){
		"cli": func(s *iamv1.AuthRequestSpec) {
			s.ClientID, s.RedirectURI = "bedrock-cli", "http://127.0.0.1:43123/callback"
		},
		"another redirect": func(s *iamv1.AuthRequestSpec) { s.RedirectURI = consoleClientSpec().RedirectURIs[1] },
		"no pkce":          func(s *iamv1.AuthRequestSpec) { s.CodeChallenge = "" },
	} {
		t.Run(name, func(t *testing.T) {
			browser, _, first := l.console(t, change)
			if len(first.SignInMethods) != 0 {
				t.Fatalf("offered: %+v", first)
			}
			if code := errorOf(t, l.factorResponse(t, browser, first.CSRF, factorStart("sax", "alice")), http.StatusBadRequest); code != "unexpected_answer" {
				t.Fatalf("start: %q", code)
			}
		})
	}
	t.Run("device flow", func(t *testing.T) {
		scopes := []string{"openid"}
		if err := l.store.StoreDeviceAuthorization(context.Background(), "bedrock-console", "device-code", "BCDFGHJK", time.Now().Add(10*time.Minute), scopes); err != nil {
			t.Fatal(err)
		}
		browser := newBrowser(t, l.server)
		first := challengeOf(t, send(t, browser, http.MethodPost, l.server.URL+"/api/v1/login/device", "", map[string]string{"userCode": "BCDFGHJK"}, nil))
		if first.Type != methods.ChallengeUsername || len(first.SignInMethods) != 0 {
			t.Fatalf("offered: %+v", first)
		}
		if code := errorOf(t, l.factorResponse(t, browser, first.CSRF, factorStart("sax", "alice")), http.StatusBadRequest); code != "unexpected_answer" {
			t.Fatalf("start: %q", code)
		}
	})
	if l.addon.Calls() != 0 {
		t.Fatal("the add-on was called")
	}
}

func TestTheFactorEndpointTakesOnlyItsOwnAnswers(t *testing.T) {
	l := newOutsideLogin(t)
	createLocalUser(t, l.client, "mallory")
	browser, id, first := l.console(t)
	if code := errorOf(t, l.factorResponse(t, browser, "", factorStart("sax", "alice")), http.StatusForbidden); code != "csrf" {
		t.Fatalf("without CSRF: %q", code)
	}
	if code := errorOf(t, l.factorResponse(t, newBrowser(t, l.server), first.CSRF, factorStart("sax", "alice")), http.StatusUnauthorized); code != "no_login" {
		t.Fatalf("another browser: %q", code)
	}
	for _, given := range []methods.Answer{
		{Type: methods.ChallengeUsername, Username: "alice"},
		{Type: methods.ChallengePassword, Password: testPassword},
		factorCheck,
		factorStart("sax", "  "),
	} {
		if code := errorOf(t, l.factorResponse(t, browser, first.CSRF, given), http.StatusBadRequest); code != "unexpected_answer" {
			t.Fatalf("%+v on /factor: %q", given, code)
		}
	}
	for _, given := range []methods.Answer{factorStart("sax", "alice"), factorCheck} {
		resp := send(t, browser, http.MethodPost, l.server.URL+"/api/v1/login/answer", first.CSRF, given, nil)
		if code := errorOf(t, resp, http.StatusBadRequest); code != "unexpected_answer" {
			t.Fatalf("%+v on /answer: %q", given, code)
		}
	}
	password := answerWith(t, l.harness, browser, first.CSRF, methods.Answer{Type: methods.ChallengeUsername, Username: "mallory"})
	resp := send(t, browser, http.MethodPost, l.server.URL+"/api/v1/login/factor", password.CSRF, factorStart("sax", "alice"), nil)
	if code := errorOf(t, resp, http.StatusBadRequest); code != "unexpected_answer" {
		t.Fatalf("a start after the username: %q", code)
	}
	if l.addon.Calls() != 0 || storedRequest(t, l.client, id).Status.Login.Step != methods.ChallengePassword {
		t.Fatal("something moved")
	}

	browser, id, waiting := l.wait(t)
	for _, given := range []methods.Answer{factorStart("sax", "mallory"), factorStart("sax", "alice")} {
		if code := errorOf(t, l.factorResponse(t, browser, waiting.CSRF, given), http.StatusBadRequest); code != "unexpected_answer" {
			t.Fatalf("a second start: %q", code)
		}
	}
	for _, given := range []methods.Answer{
		{Type: methods.ChallengePassword, Password: testPassword},
		{Type: methods.ChallengeTOTP, Code: "123456"},
		{Type: methods.ChallengeRecovery, Code: "aaaaa-bbbbb"},
		{Type: AnswerSAxessStart, Username: "alice"},
	} {
		resp := send(t, browser, http.MethodPost, l.server.URL+"/api/v1/login/answer", waiting.CSRF, given, nil)
		if code := errorOf(t, resp, http.StatusBadRequest); code != "unexpected_answer" {
			t.Fatalf("%+v while waiting: %q", given, code)
		}
	}
	if login := storedRequest(t, l.client, id).Status.Login; login.Username != "alice" || login.Step != methods.ChallengeFactor {
		t.Fatalf("login %+v", login)
	}
}

func TestANameThatCannotUseTheMethodSeesTheSameScreen(t *testing.T) {
	l := newOutsideLogin(t)
	createLocalUser(t, l.client, "outsider")
	pending := createLocalUser(t, l.client, "pending")
	createOutsideCredential(t, l.client, pending, "sax", false)
	without := createLocalUser(t, l.client, "without")
	disabled := createLocalUser(t, l.client, "disabled")
	createOutsideCredential(t, l.client, disabled, "sax", true)
	disabled.Spec.Disabled = true
	if err := l.client.Update(context.Background(), disabled); err != nil {
		t.Fatal(err)
	}
	group := &iamv1.Group{ObjectMeta: metav1.ObjectMeta{Name: "ops", Namespace: release.SystemNamespace}}
	if err := l.client.Get(context.Background(), client.ObjectKeyFromObject(group), group); err != nil {
		t.Fatal(err)
	}
	group.Spec.Members = []string{"alice", pending.Name, without.Name, disabled.Name}
	if err := l.client.Update(context.Background(), group); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"nobody", "outsider", "pending", "without", "disabled", "not a name/"} {
		t.Run(name, func(t *testing.T) {
			l.offset.Store(0)
			browser, id, first := l.console(t)
			waiting := l.factor(t, browser, first.CSRF, factorStart("sax", name))
			if waiting.Type != methods.ChallengeFactor || waiting.Error != nil || waiting.Factor == nil || len(waiting.Factor.Code) != 4 {
				t.Fatalf("waiting %+v", waiting)
			}
			checked := l.factor(t, browser, waiting.CSRF, factorCheck)
			if checked.Type != methods.ChallengeFactor || checked.Error != nil || checked.CSRF != waiting.CSRF {
				t.Fatalf("checked %+v", checked)
			}
			l.offset.Store(int64(3 * time.Minute))
			ended := l.factor(t, browser, waiting.CSRF, factorCheck)
			if errorCode(ended) != errorExpired || storedRequest(t, l.client, id).Status.Subject != "" {
				t.Fatalf("ended %+v", ended)
			}
		})
	}
	if l.addon.Calls() != 0 {
		t.Fatal("the add-on was called")
	}
}

func TestOutsideSignInLimits(t *testing.T) {
	from := func(n int) http.Header { return http.Header{"X-Forwarded-For": {"10.0.0." + string(rune('0'+n))}} }
	t.Run("starts per username from any address", func(t *testing.T) {
		l := newOutsideLogin(t)
		for attempt := range 10 {
			browser, _, first := l.console(t)
			if got := challengeOf(t, l.factorResponse(t, browser, first.CSRF, factorStart("sax", "nobody"), from(attempt))); got.Type != methods.ChallengeFactor {
				t.Fatalf("start %d: %+v", attempt, got)
			}
		}
		browser, id, first := l.console(t)
		got := l.factor(t, browser, first.CSRF, factorStart("sax", "nobody"))
		if got.Type != methods.ChallengeUsername || errorCode(got) != methods.FailureRateLimited || got.CSRF != first.CSRF {
			t.Fatalf("the 11th start: %+v", got)
		}
		if storedRequest(t, l.client, id).Status.Login.Step != methods.ChallengeUsername {
			t.Fatal("the state moved")
		}
	})
	t.Run("checks do not spend the password attempts", func(t *testing.T) {
		l := newOutsideLogin(t)
		browser, _, waiting := l.wait(t)
		for attempt := range 10 {
			if got := l.factor(t, browser, waiting.CSRF, factorCheck); got.Error != nil {
				t.Fatalf("check %d: %+v", attempt, got)
			}
		}
		calls := l.addon.Calls()
		got := l.factor(t, browser, waiting.CSRF, factorCheck)
		if got.Type != methods.ChallengeFactor || errorCode(got) != methods.FailureRateLimited || got.CSRF != waiting.CSRF || l.addon.Calls() != calls {
			t.Fatalf("the 11th check: %+v", got)
		}
		browser, _, first := l.console(t)
		password := answerWith(t, l.harness, browser, first.CSRF, methods.Answer{Type: methods.ChallengeUsername, Username: "alice"})
		done := answerWith(t, l.harness, browser, password.CSRF, methods.Answer{Type: methods.ChallengePassword, Password: testPassword})
		if done.Type != methods.ChallengeDone {
			t.Fatalf("password sign-in: %+v", done)
		}
	})
}

func TestAFactorProviderNamedSaxessWorksBesideTheBuiltIn(t *testing.T) {
	builtIn := &SAxessConfig{Backend: &fakeSAxess{}, ClientID: "bedrock-console", RedirectURI: testConsoleRedirect}
	l := outsideLoginOf(t, newHarnessWithSAxess(t, methods.NewRateLimiter(100, time.Minute), nil, builtIn), "saxess")
	browser, id, first := l.console(t)
	if !first.SAxess || len(first.SignInMethods) != 1 {
		t.Fatalf("both must be offered: %+v", first)
	}
	waiting := l.factor(t, browser, first.CSRF, factorStart("saxess", "alice"))
	if waiting.Type != methods.ChallengeFactor {
		t.Fatalf("waiting %+v", waiting)
	}
	l.addon.Decide(factor.StateApproved)
	done := l.factor(t, browser, waiting.CSRF, factorCheck)
	login := storedRequest(t, l.client, id).Status.Login
	if done.Type != methods.ChallengeDone || login.PrimaryCredential != string(l.credential.UID) || login.Provider != "" {
		t.Fatalf("done %+v, login %+v", done, login)
	}

	create(t, l.client, &iamv1.Group{
		ObjectMeta: metav1.ObjectMeta{Name: iamv1.GroupAdmins, Namespace: release.SystemNamespace},
		Spec:       iamv1.GroupSpec{Members: []string{"alice"}},
	})
	browser, id, first = l.console(t)
	pending := answerWith(t, l.harness, browser, first.CSRF, methods.Answer{Type: AnswerSAxessStart, Username: "alice"})
	builtIn.Backend.(*fakeSAxess).approve(t, string(l.user.UID))
	done = answerWith(t, l.harness, browser, pending.CSRF, methods.Answer{Type: ChallengeSAxess})
	login = storedRequest(t, l.client, id).Status.Login
	if done.Type != methods.ChallengeDone || login.PrimaryCredential != "" || login.Provider != string(l.user.UID) || len(l.addon.Challenges()) != 1 {
		t.Fatalf("the built-in: %+v, login %+v", done, login)
	}
}

func TestASecondFactorProviderIsNotOnTheSignInPage(t *testing.T) {
	l := newOutsideLogin(t)
	second := factortest.Provider("duo")
	second.Spec.Uses = []string{iamv1.FactorUseSecondFactor}
	create(t, l.client, second)
	browser, _, first := l.console(t)
	if len(first.SignInMethods) != 1 || first.SignInMethods[0].Name != "sax" {
		t.Fatalf("offered %+v", first.SignInMethods)
	}
	if code := errorOf(t, l.factorResponse(t, browser, first.CSRF, factorStart("duo", "alice")), http.StatusBadRequest); code != "unexpected_answer" {
		t.Fatalf("start: %q", code)
	}
}

// enrollTOTPFor confirms the enrollment with the code of the step before, so the
// code of this step still signs in.
func enrollTOTPFor(t *testing.T, c client.Client, user iamv1.User) []byte {
	t.Helper()
	totp := methods.NewTOTP(c, rand.Reader, func(context.Context) (string, error) { return "https://sso.example.test", nil })
	enrollment, err := totp.Enroll(context.Background(), user, methods.Answer{})
	if err != nil {
		t.Fatal(err)
	}
	seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(enrollment.TOTP.Secret)
	if err != nil {
		t.Fatal(err)
	}
	confirm := methods.Answer{Type: methods.ChallengeTOTPEnroll, Code: methods.TOTPCode(seed, methods.TOTPStep(time.Now())-1)}
	result, err := totp.Complete(context.Background(), methods.Flow{Now: time.Now()}, user, confirm)
	if err != nil || result.Subject == nil {
		t.Fatalf("confirm: %+v, %v", result, err)
	}
	return seed
}
