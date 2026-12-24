package saxesstest

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	authnaccount "github.com/cloudyfolks-io/bedrock/internal/authn/account"
	"github.com/cloudyfolks-io/bedrock/internal/authn/methods"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const (
	provider     = "saxess"
	providerPath = "/api/v1/account/factors/" + provider
	password     = "saxess-e2e-passphrase"
	// Only has sAxess as a second factor.
	onlyUser = "saxess-only"
	// Has TOTP and sAxess.
	totpUser = "saxess-totp"
)

// Installation is what the flow runs against.
type Installation struct {
	// Host is the platform host.
	Host string
	// Transport reaches sso.<Host> and the add-on address and trusts their CA.
	Transport     http.RoundTripper
	Kube          client.Client
	ConsoleSecret string
	// Docs is docs/authn.md, whose FactorProvider the flow applies.
	Docs []byte
	// Admin runs "bedrock saxess" in the add-on.
	Admin func(args ...string) (string, error)
	// Toggle turns the add-on on or off and returns when it is.
	Toggle func(t *testing.T, on bool)
	// Now is the clock of the sign-in server.
	Now func() time.Time
	// Expire returns when the clock of the sign-in server is past deadline.
	Expire func(t *testing.T, deadline time.Time)
	// Enabled checks what only this installation has, once the add-on serves.
	Enabled func(t *testing.T)
	// Answered sees every answer to a phone.
	Answered func(t *testing.T, response *http.Response)
	// Attempt waits before a password, a code or a recovery code is checked.
	Attempt func(t *testing.T, username string)
}

func (in *Installation) attempt(t *testing.T, username string) {
	if in.Attempt != nil {
		in.Attempt(t, username)
	}
}

// documentedProvider is the FactorProvider of docs/authn.md with the second
// use added, as the docs say to.
func documentedProvider(t *testing.T, docs []byte) iamv1.FactorProvider {
	t.Helper()
	for _, block := range strings.Split(string(docs), "```") {
		body, isYAML := strings.CutPrefix(block, "yaml\n")
		if !isYAML || !strings.Contains(body, "kind: FactorProvider") {
			continue
		}
		var out iamv1.FactorProvider
		if err := yaml.UnmarshalStrict([]byte(body), &out); err != nil {
			t.Fatalf("the FactorProvider of docs/authn.md: %v", err)
		}
		out.Spec.Uses = append(out.Spec.Uses, iamv1.FactorUseSecondFactor)
		return out
	}
	t.Fatal("docs/authn.md has no FactorProvider")
	return iamv1.FactorProvider{}
}

type flow struct {
	in       *Installation
	provider iamv1.FactorProvider

	users         map[string]*person
	recoveryCodes []string
	totpSeed      []byte
	totpStep      int64
}

type person struct {
	username string
	card     Card
	phone    *Phone
	// browser holds the session that the account page uses.
	browser *browser
}

func (f *flow) get(t *testing.T, name string, into client.Object) error {
	t.Helper()
	return f.in.Kube.Get(context.Background(), client.ObjectKey{Namespace: release.SystemNamespace, Name: name}, into)
}

func (f *flow) applyProvider(t *testing.T) {
	t.Helper()
	applied := f.provider.DeepCopy()
	if err := f.in.Kube.Create(context.Background(), applied); err != nil {
		t.Fatalf("create the FactorProvider: %v", err)
	}
}

func (f *flow) deleteProvider(t *testing.T) {
	t.Helper()
	if err := client.IgnoreNotFound(f.in.Kube.Delete(context.Background(), f.provider.DeepCopy())); err != nil {
		t.Errorf("delete the FactorProvider: %v", err)
	}
}

func (f *flow) createUser(t *testing.T, username string) {
	t.Helper()
	user := iamv1.User{
		ObjectMeta: metav1.ObjectMeta{Namespace: release.SystemNamespace, Name: iamv1.UserObjectName(username)},
		Spec: iamv1.UserSpec{
			Username: username, DisplayName: username, Email: username + "@bedrock.test",
			Groups: []string{iamv1.GroupAdmins}, Methods: []string{iamv1.MethodPassword},
		},
	}
	ctx := context.Background()
	if err := f.in.Kube.Create(ctx, &user); err != nil {
		t.Fatalf("create the user %s: %v", username, err)
	}
	if err := methods.SetPassword(ctx, f.in.Kube, rand.Reader, user, password); err != nil {
		t.Fatalf("set the password of %s: %v", username, err)
	}
	f.users[username] = &person{username: username, card: NewCard(t)}
}

// removeUsers removes the users of the flow with their Credentials and logins.
func (f *flow) removeUsers(t *testing.T) {
	ctx := context.Background()
	for _, username := range []string{onlyUser, totpUser} {
		name := iamv1.UserObjectName(username)
		var credentials iamv1.CredentialList
		if err := f.in.Kube.List(ctx, &credentials, client.InNamespace(release.SystemNamespace), client.MatchingFields{"spec.userRef": name}); err != nil {
			t.Errorf("list the Credentials of %s: %v", username, err)
		}
		for i := range credentials.Items {
			if err := client.IgnoreNotFound(f.in.Kube.Delete(ctx, &credentials.Items[i])); err != nil {
				t.Errorf("delete the Credential %s: %v", credentials.Items[i].Name, err)
			}
		}
		if err := authnaccount.RevokeLogins(ctx, f.in.Kube, name, ""); err != nil {
			t.Errorf("revoke the logins of %s: %v", username, err)
		}
		user := iamv1.User{ObjectMeta: metav1.ObjectMeta{Namespace: release.SystemNamespace, Name: name}}
		if err := client.IgnoreNotFound(f.in.Kube.Delete(ctx, &user)); err != nil {
			t.Errorf("delete the user %s: %v", username, err)
		}
	}
}

func (f *flow) code(t *testing.T) string {
	t.Helper()
	for methods.TOTPStep(f.in.Now()) <= f.totpStep {
		time.Sleep(time.Second)
	}
	f.totpStep = methods.TOTPStep(f.in.Now())
	return methods.TOTPCode(f.totpSeed, f.totpStep)
}

// addDevice adds a phone on the account page. It stays pending.
func (f *flow) addDevice(t *testing.T, p *person, card Card) *Phone {
	t.Helper()
	var shown struct {
		Display struct {
			Text   string `json:"text"`
			Values []struct {
				Label string `json:"label"`
				Value string `json:"value"`
			} `json:"values"`
			QR string `json:"qr"`
		} `json:"display"`
	}
	f.in.attempt(t, p.username)
	p.browser.change(t, http.MethodPost, providerPath, map[string]any{"password": password}, http.StatusOK, &shown)
	values := map[string]string{}
	for _, value := range shown.Display.Values {
		values[value.Label] = value.Value
	}
	var scanned struct{ Token, Payload string }
	if err := json.Unmarshal([]byte(shown.Display.QR), &scanned); err != nil || scanned.Token != values["Invite token"] || scanned.Payload != values["Invite payload"] {
		t.Fatalf("the QR code does not hold the values of the account page: %v", err)
	}
	server, err := url.Parse(values["Server"])
	if err != nil || server.Scheme != "https" || server.Host == "" {
		t.Fatalf("the account page shows the server %q", values["Server"])
	}
	phone := &Phone{
		server: values["Server"], email: p.username + "@bedrock.test", card: card, answered: f.in.Answered,
		http: &http.Client{Transport: f.in.Transport, Timeout: time.Minute},
	}
	phone.register(t, scanned.Token, scanned.Payload)
	return phone
}

func (f *flow) admin(t *testing.T, args ...string) string {
	t.Helper()
	out, err := f.in.Admin(args...)
	if err != nil {
		t.Fatalf("bedrock saxess %v: %v: %s", args, err, out)
	}
	return out
}

func (f *flow) approve(t *testing.T, phone *Phone) {
	t.Helper()
	f.admin(t, "approve", phone.DeviceID, "--public-key", phone.card.Address())
}

// device returns the columns of the row of a device, which are empty when the
// list has none.
func (f *flow) device(t *testing.T, id string) []string {
	t.Helper()
	for _, line := range strings.Split(f.admin(t, "devices"), "\n") {
		if fields := strings.Fields(line); len(fields) > 5 && fields[0] == id {
			return fields
		}
	}
	return nil
}

func (f *flow) confirm(t *testing.T, p *person, state string) []string {
	t.Helper()
	var confirmed struct {
		State         string   `json:"state"`
		RecoveryCodes []string `json:"recoveryCodes"`
	}
	p.browser.change(t, http.MethodPost, providerPath+"/confirm", nil, http.StatusOK, &confirmed)
	if confirmed.State != state {
		t.Fatalf("confirm: state %q, want %s", confirmed.State, state)
	}
	return confirmed.RecoveryCodes
}

func (f *flow) requireSecondFactorCredential(t *testing.T, username string) {
	t.Helper()
	var credential iamv1.Credential
	if err := f.get(t, iamv1.CredentialName(iamv1.UserObjectName(username), provider), &credential); err != nil {
		t.Fatal(err)
	}
	if !credential.Spec.SecondFactor || credential.Status.EnrolledAt == nil || len(credential.OwnerReferences) != 1 {
		t.Fatalf("Credential %s: %+v %+v", credential.Name, credential.Spec, credential.Status)
	}
}

func (f *flow) signedIn(t *testing.T, b *browser, ch challenge, want ...string) {
	t.Helper()
	got := b.amr(t, ch)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("the sign-in has amr %v, want %v", got, want)
	}
}

func hasChoice(choices []choice) bool {
	return slices.ContainsFunc(choices, func(c choice) bool { return c.Name == provider && c.DisplayName != "" })
}

// signInStart presses the button of the method on the username screen.
func (f *flow) signInStart(t *testing.T, b *browser, username string) challenge {
	t.Helper()
	ch := b.open(t)
	if !hasChoice(ch.SignInMethods) {
		t.Fatalf("the username screen offers %+v", ch.SignInMethods)
	}
	return b.factor(t, ch, map[string]any{"type": "factor-start", "method": provider, "username": username})
}

func secondStart(t *testing.T, b *browser, ch challenge) challenge {
	t.Helper()
	return b.factor(t, ch, map[string]any{"type": "factor-start", "method": provider})
}

// requestOf is what a wait put on the phone.
func (f *flow) requestOf(t *testing.T, phone *Phone, ch challenge, title string) Request {
	t.Helper()
	ch.require(t, "factor")
	if ch.Factor == nil || len(ch.Factor.Code) != 4 {
		t.Fatalf("the wait shows %+v", ch.Factor)
	}
	request := phone.pending(t)
	if request.Title != title || !strings.Contains(request.Body, ch.Factor.Code) {
		t.Fatalf("notification %q %q, want %q with the code %s", request.Title, request.Body, title, ch.Factor.Code)
	}
	return request
}

// approveWait approves on the phone and checks the approval in the browser.
func (f *flow) approveWait(t *testing.T, b *browser, phone *Phone, ch challenge, title string) challenge {
	t.Helper()
	request := f.requestOf(t, phone, ch, title)
	if status := phone.consent(t, request, phone.card); status != http.StatusOK {
		t.Fatalf("consent: %d", status)
	}
	return b.check(t, ch)
}

// secondFactor signs in with the password and confirms on the phone.
func (f *flow) secondFactor(t *testing.T, p *person, step string) *browser {
	t.Helper()
	b := newBrowser(t, f.in)
	ch := b.password(t, p.username, password).require(t, step)
	if !hasChoice(ch.Factors) {
		t.Fatalf("the second factor screen offers %+v", ch.Factors)
	}
	done := f.approveWait(t, b, p.phone, secondStart(t, b, ch), "Second factor request")
	f.signedIn(t, b, done, "pwd", provider)
	return b
}

func (f *flow) recovery(t *testing.T, b *browser, username string, ch challenge) {
	t.Helper()
	code := f.recoveryCodes[0]
	f.recoveryCodes = f.recoveryCodes[1:]
	f.in.attempt(t, username)
	b.answer(t, ch, map[string]any{"type": "recovery", "code": code}).require(t, "done")
}

// onlyByRecovery signs in the user whose only second factor cannot confirm:
// the password alone is not enough, and only a recovery code lets the user in.
func (f *flow) onlyByRecovery(t *testing.T, offered bool) {
	t.Helper()
	b := newBrowser(t, f.in)
	ch := b.password(t, onlyUser, password).require(t, "factor")
	if !slices.Equal(ch.Methods, []string{iamv1.MethodRecovery}) || hasChoice(ch.Factors) != offered {
		t.Fatalf("the second factor screen has methods %v and factors %+v", ch.Methods, ch.Factors)
	}
	refused := secondStart(t, b, ch)
	if refused.Type != "factor" || refused.Factor != nil || refused.failure() != "factor_unavailable" {
		t.Fatalf("factor start: %q %q, want factor_unavailable", refused.Type, refused.failure())
	}
	f.recovery(t, b, onlyUser, refused)
}

// totpWorks signs in the other user with the password and TOTP.
func (f *flow) totpWorks(t *testing.T) *browser {
	t.Helper()
	b := newBrowser(t, f.in)
	ch := b.password(t, totpUser, password).require(t, "totp")
	f.in.attempt(t, totpUser)
	f.signedIn(t, b, b.answer(t, ch, map[string]any{"type": "totp", "code": f.code(t)}), "pwd", "otp")
	return b
}

// Run proves the add-on: enrolment, both uses, what fails, turning it off and
// on again, and removal. It leaves the add-on off and nothing of its own.
func Run(t *testing.T, in Installation) {
	f := &flow{in: &in, provider: documentedProvider(t, in.Docs), users: map[string]*person{}}
	if len(f.provider.Spec.Groups) != 1 || f.provider.Spec.Groups[0] != iamv1.GroupAdmins || f.provider.Name != provider {
		t.Fatalf("the FactorProvider of the docs is %s for %v", f.provider.Name, f.provider.Spec.Groups)
	}
	var existing iamv1.FactorProvider
	if err := f.get(t, provider, &existing); !apierrors.IsNotFound(err) {
		t.Fatalf("a FactorProvider %s is there before the flow: %v", provider, err)
	}
	t.Cleanup(func() {
		f.deleteProvider(t)
		f.removeUsers(t)
		f.in.Toggle(t, false)
	})
	step := func(name string, run func(t *testing.T)) {
		t.Helper()
		if !t.Run(name, run) {
			t.FailNow()
		}
	}
	var only, totp *person
	var onlyBrowser, totpBrowser *browser

	step("turn on and register", func(t *testing.T) {
		f.createUser(t, onlyUser)
		f.createUser(t, totpUser)
		only, totp = f.users[onlyUser], f.users[totpUser]
		f.in.Toggle(t, true)
		f.applyProvider(t)
		if f.in.Enabled != nil {
			f.in.Enabled(t)
		}
	})

	step("add, approve and confirm a device", func(t *testing.T) {
		only.browser = newBrowser(t, f.in)
		f.signedIn(t, only.browser, only.browser.password(t, onlyUser, password), "pwd")
		only.phone = f.addDevice(t, only, only.card)
		f.confirm(t, only, "pending")
		if status, _ := only.phone.Details(t); status != http.StatusUnauthorized {
			t.Fatalf("get-details of a pending device: %d", status)
		}
		if out, err := f.in.Admin("approve", only.phone.DeviceID, "--public-key", NewCard(t).Address()); err == nil {
			t.Fatalf("approval with the key of another card: %s", out)
		}
		f.confirm(t, only, "pending")
		if row := f.device(t, only.phone.DeviceID); len(row) == 0 || row[1] != onlyUser || row[3] != "pending" || row[5] != only.card.Address() {
			t.Fatalf("devices: %v", row)
		}
		f.approve(t, only.phone)
		f.recoveryCodes = f.confirm(t, only, "ready")
		if len(f.recoveryCodes) != 10 {
			t.Fatalf("%d recovery codes, want 10", len(f.recoveryCodes))
		}
		f.requireSecondFactorCredential(t, onlyUser)
		if status, listed := only.phone.Details(t); status != http.StatusOK || !listed {
			t.Fatalf("get-details: %d, device listed %t", status, listed)
		}
	})

	step("add a device next to TOTP", func(t *testing.T) {
		totp.browser = newBrowser(t, f.in)
		f.signedIn(t, totp.browser, totp.browser.password(t, totpUser, password), "pwd")
		var enrolment struct {
			Secret string `json:"secret"`
		}
		totp.browser.change(t, http.MethodPost, "/api/v1/account/totp", nil, http.StatusOK, &enrolment)
		seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(enrolment.Secret))
		if err != nil {
			t.Fatal(err)
		}
		f.totpSeed = seed
		f.in.attempt(t, totpUser)
		totp.browser.change(t, http.MethodPost, "/api/v1/account/totp/verify", map[string]any{"code": f.code(t)}, http.StatusOK, nil)
		totp.phone = f.addDevice(t, totp, totp.card)
		f.approve(t, totp.phone)
		if codes := f.confirm(t, totp, "ready"); len(codes) != 0 {
			t.Fatalf("a user with recovery codes gets %d new ones", len(codes))
		}
		f.requireSecondFactorCredential(t, totpUser)
	})

	step("sign in without a password", func(t *testing.T) {
		b := newBrowser(t, f.in)
		ch := f.signInStart(t, b, onlyUser)
		request := f.requestOf(t, only.phone, ch, "Sign-in request")
		// The approved phone of another user neither sees nor answers it.
		if slices.ContainsFunc(totp.phone.waiting(t), func(r Request) bool { return r.ID == request.ID }) {
			t.Fatalf("the phone of %s shows the request of %s", totpUser, onlyUser)
		}
		if status := totp.phone.consent(t, request, totp.card); status != http.StatusForbidden {
			t.Fatalf("approval by the phone of another user: %d", status)
		}
		ch = b.check(t, ch).require(t, "factor")
		if status := only.phone.consent(t, request, NewCard(t)); status != http.StatusForbidden {
			t.Fatalf("approval by another card: %d", status)
		}
		ch = b.check(t, ch).require(t, "factor")
		if status := only.phone.consent(t, request, only.card); status != http.StatusOK {
			t.Fatalf("consent: %d", status)
		}
		f.signedIn(t, b, b.check(t, ch), provider)
	})

	step("sign in with it as the second factor", func(t *testing.T) {
		f.secondFactor(t, only, "factor")
		f.secondFactor(t, totp, "totp")
	})

	step("a request that loses its device is denied", func(t *testing.T) {
		second := f.addDevice(t, only, NewCard(t))
		f.approve(t, second)
		b := newBrowser(t, f.in)
		ch := f.signInStart(t, b, onlyUser)
		request := f.requestOf(t, second, ch, "Sign-in request")
		if status := second.consent(t, request, second.card); status != http.StatusOK {
			t.Fatalf("consent: %d", status)
		}
		// The app has no path to deny: an administrator takes the approval back.
		f.admin(t, "revoke", second.DeviceID)
		if denied := b.check(t, ch); denied.Type != "error" || denied.failure() != "denied" {
			t.Fatalf("check: %q %q, want denied", denied.Type, denied.failure())
		}
	})

	step("a request that nobody approves expires", func(t *testing.T) {
		b := newBrowser(t, f.in)
		ch := b.password(t, onlyUser, password).require(t, "factor")
		ch = secondStart(t, b, ch)
		f.requestOf(t, only.phone, ch, "Second factor request")
		ch = b.check(t, ch).require(t, "factor")
		f.in.Expire(t, ch.Factor.ExpiresAt)
		if expired := b.check(t, ch); expired.Type != "error" || expired.failure() != "expired" {
			t.Fatalf("check: %q %q, want expired", expired.Type, expired.failure())
		}
	})

	step("turned off it lets nobody in with the password alone", func(t *testing.T) {
		f.in.Toggle(t, false)
		totpBrowser = f.totpWorks(t)
		f.onlyByRecovery(t, true)
		b := newBrowser(t, f.in)
		if refused := f.signInStart(t, b, onlyUser); refused.Type != "username" || refused.failure() != "factor_unavailable" {
			t.Fatalf("sign-in start: %q %q, want factor_unavailable", refused.Type, refused.failure())
		}
	})

	step("turned on again its devices are still there", func(t *testing.T) {
		f.in.Toggle(t, true)
		if row := f.device(t, only.phone.DeviceID); len(row) == 0 || row[3] != "approved" {
			t.Fatalf("devices: %v", row)
		}
		onlyBrowser = f.secondFactor(t, only, "factor")
	})

	step("a deleted provider drops nobody to the password alone", func(t *testing.T) {
		f.deleteProvider(t)
		f.onlyByRecovery(t, false)
		f.totpWorks(t)
		if ch := newBrowser(t, f.in).open(t); hasChoice(ch.SignInMethods) {
			t.Fatalf("the username screen still offers %+v", ch.SignInMethods)
		}
		f.applyProvider(t)
	})

	step("the user removes the device", func(t *testing.T) {
		f.in.attempt(t, onlyUser)
		onlyBrowser.change(t, http.MethodDelete, providerPath, map[string]any{"password": password}, http.StatusNoContent, nil)
		if status, _ := only.phone.Details(t); status != http.StatusUnauthorized {
			t.Fatalf("get-details after the removal: %d", status)
		}
		if row := f.device(t, only.phone.DeviceID); row != nil {
			t.Fatalf("devices after the removal: %v", row)
		}
		for _, method := range []string{provider, iamv1.MethodRecovery} {
			var credential iamv1.Credential
			if err := f.get(t, iamv1.CredentialName(iamv1.UserObjectName(onlyUser), method), &credential); !apierrors.IsNotFound(err) {
				t.Fatalf("the Credential of %s after the removal: %v", method, err)
			}
		}
		b := newBrowser(t, f.in)
		f.signedIn(t, b, b.password(t, onlyUser, password), "pwd")
		// So that the add-on keeps nothing of the flow either.
		f.in.attempt(t, totpUser)
		totpBrowser.change(t, http.MethodDelete, providerPath, map[string]any{"code": f.code(t)}, http.StatusNoContent, nil)
	})
}
