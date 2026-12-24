package account

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"path"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/factor/factortest"
	"github.com/cloudyfolks-io/bedrock/internal/authn/login"
	"github.com/cloudyfolks-io/bedrock/internal/authn/methods"
	"github.com/cloudyfolks-io/bedrock/internal/authn/policy"
	"github.com/cloudyfolks-io/bedrock/internal/authn/store"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const factorPath = "/api/v1/account/factors/sax"

type factorHarness struct {
	harness
	addon *factortest.Addon
	// ahead moves the clock of the account API.
	ahead *atomic.Int64
	// slots counts the argon2 slots that are held, and taken how often one was.
	slots, taken *atomic.Int64
	// onSettings runs once, in the next request that reads the Settings.
	onSettings *atomic.Pointer[func()]
}

type addAnswer struct {
	Display struct {
		Text   string `json:"text"`
		QR     string `json:"qr"`
		Values []struct {
			Label string `json:"label"`
			Value string `json:"value"`
		} `json:"values"`
	} `json:"display"`
	ExpiresAt metav1.Time `json:"expiresAt"`
}

type confirmAnswer struct {
	State         string   `json:"state"`
	RecoveryCodes []string `json:"recoveryCodes"`
}

func newFactorHarness(t *testing.T, uses ...string) factorHarness {
	t.Helper()
	f := factorHarness{addon: factortest.Start(t), ahead: &atomic.Int64{}, slots: &atomic.Int64{}, taken: &atomic.Int64{}, onSettings: &atomic.Pointer[func()]{}}
	f.harness = newHarness(t)
	settings := func(context.Context) (policy.Settings, error) {
		if hook := f.onSettings.Swap(nil); hook != nil {
			(*hook)()
		}
		return policy.Settings{SessionTTL: 12 * time.Hour, LockoutThreshold: 5, Host: "example.test"}, nil
	}
	f.registry[iamv1.MethodLDAP] = methods.NewLDAP(f.client, func(context.Context, iamv1.IdentityProvider, []byte) (methods.LDAPConn, error) {
		return nil, errors.New("no directory")
	})
	f.server = httptest.NewTLSServer(Handler(Deps{
		Store: f.store, Client: f.client, Methods: f.registry, Settings: settings, Random: rand.Reader,
		Clock:         func() time.Time { return time.Now().Add(time.Duration(f.ahead.Load())) },
		Limiter:       methods.NewRateLimiter(100, time.Minute),
		FactorCertDir: f.addon.CertDir,
		FactorDial:    f.addon.Dial,
		Slot: func(context.Context) (func(), bool) {
			f.taken.Add(1)
			f.slots.Add(1)
			return func() { f.slots.Add(-1) }, true
		},
	}))
	t.Cleanup(f.server.Close)
	provider := factortest.Provider("sax", "ops")
	provider.Spec.Uses = uses
	create(t, f.client, provider, &iamv1.Group{
		ObjectMeta: metav1.ObjectMeta{Name: "ops", Namespace: release.SystemNamespace},
		Spec:       iamv1.GroupSpec{Members: []string{"alice"}},
	})
	return f
}

type browser struct {
	user         *iamv1.User
	cookie, csrf string
}

func signedIn(t *testing.T, f factorHarness, username, source string) browser {
	t.Helper()
	user := createUser(t, f.harness, username, source)
	cookie := loginAs(t, f.harness, user)
	return browser{user: user, cookie: cookie, csrf: accountOf(t, f.harness, cookie).CSRF}
}

func (b browser) do(t *testing.T, f factorHarness, method, path string, body any) *http.Response {
	t.Helper()
	return call(t, f.harness, method, path, b.cookie, b.csrf, body)
}

var withPassword = map[string]string{"password": testPassword}

func (b browser) add(t *testing.T, f factorHarness) addAnswer {
	t.Helper()
	return decode[addAnswer](t, b.do(t, f, http.MethodPost, factorPath, withPassword), http.StatusOK)
}

func (b browser) confirm(t *testing.T, f factorHarness) confirmAnswer {
	t.Helper()
	return decode[confirmAnswer](t, b.do(t, f, http.MethodPost, factorPath+"/confirm", nil), http.StatusOK)
}

func (b browser) enrol(t *testing.T, f factorHarness) confirmAnswer {
	t.Helper()
	b.add(t, f)
	f.addon.Approve()
	return b.confirm(t, f)
}

func credentialOf(t *testing.T, f factorHarness, user, method string) (iamv1.Credential, bool) {
	t.Helper()
	var credential iamv1.Credential
	found := exists(t, f.client, &credential, iamv1.CredentialName(user, method))
	return credential, found
}

func usableFor(t *testing.T, f factorHarness, user *iamv1.User, use string) bool {
	t.Helper()
	_, usable, err := store.OutsideCredential(context.Background(), f.client, *user, []string{"ops"}, "sax", use)
	if err != nil {
		t.Fatal(err)
	}
	return usable
}

func factorsOf(t *testing.T, f factorHarness, b browser) []factorView {
	t.Helper()
	return accountOf(t, f.harness, b.cookie).Factors
}

func requireEveryone(t *testing.T, f factorHarness) {
	t.Helper()
	create(t, f.client, &iamv1.Group{
		ObjectMeta: metav1.ObjectMeta{Name: "strict", Namespace: release.SystemNamespace},
		Spec:       iamv1.GroupSpec{Members: []string{"alice"}, RequireSecondFactor: true},
	})
}

func TestAddAndConfirmAFactor(t *testing.T) {
	f := newFactorHarness(t, iamv1.FactorUseSignIn, iamv1.FactorUseSecondFactor)
	alice := signedIn(t, f, "alice", "")
	if got := factorsOf(t, f, alice); !slices.Equal(got, []factorView{{Name: "sax", DisplayName: "Phone sax"}}) {
		t.Fatalf("before: %+v", got)
	}
	if proof := accountOf(t, f.harness, alice.cookie).Proof; proof != "password" {
		t.Fatalf("proof %q", proof)
	}
	added := alice.add(t, f)
	if added.Display.Text != "Scan the code" || added.Display.QR != "addon:abc" || len(added.Display.Values) != 1 || added.ExpiresAt.IsZero() {
		t.Fatalf("added %+v", added)
	}
	credential, found := credentialOf(t, f, "alice", "sax")
	if !found || !credential.Spec.SecondFactor || credential.Status.EnrolledAt != nil || credential.Spec.UserRef != "alice" {
		t.Fatalf("pending credential %+v", credential)
	}
	if owners := credential.OwnerReferences; len(owners) != 1 || owners[0].Kind != "User" || owners[0].UID != alice.user.UID {
		t.Fatalf("owner %+v", owners)
	}
	if enrolments := f.addon.Enrolments(); len(enrolments) != 1 || enrolments[0].Username != "alice" || enrolments[0].Email != "alice@example.test" {
		t.Fatalf("enrolments %+v", enrolments)
	}
	if _, known := f.addon.Subjects()[string(credential.UID)]; !known {
		t.Fatalf("the subject must be the UID of the Credential: %v", f.addon.Subjects())
	}
	if usableFor(t, f, alice.user, iamv1.FactorUseSignIn) || factorsOf(t, f, alice)[0] != (factorView{Name: "sax", DisplayName: "Phone sax", Pending: true}) {
		t.Fatal("a pending factor must not sign in")
	}
	if early := alice.confirm(t, f); early.State != "pending" || early.RecoveryCodes != nil {
		t.Fatalf("confirm before approval: %+v", early)
	}
	if credential, _ := credentialOf(t, f, "alice", "sax"); credential.Status.EnrolledAt != nil {
		t.Fatal("confirm before approval must keep the credential pending")
	}

	f.addon.Approve()
	confirmed := alice.confirm(t, f)
	if confirmed.State != "ready" || len(confirmed.RecoveryCodes) != 10 {
		t.Fatalf("confirmed %+v", confirmed)
	}
	if !usableFor(t, f, alice.user, iamv1.FactorUseSignIn) || !usableFor(t, f, alice.user, iamv1.FactorUseSecondFactor) {
		t.Fatal("the confirmed factor must be usable")
	}
	if factorsOf(t, f, alice)[0] != (factorView{Name: "sax", DisplayName: "Phone sax", Enrolled: true}) {
		t.Fatalf("after: %+v", factorsOf(t, f, alice))
	}
	if again := alice.confirm(t, f); again.State != "ready" || again.RecoveryCodes != nil {
		t.Fatalf("the codes are shown once: %+v", again)
	}

	// Another device goes to the same Credential.
	alice.add(t, f)
	if after, _ := credentialOf(t, f, "alice", "sax"); after.UID != credential.UID || after.Status.EnrolledAt == nil {
		t.Fatalf("another device: %+v", after)
	}
}

// A recovery code answers a second factor only.
func TestASignInFactorGetsNoRecoveryCodes(t *testing.T) {
	f := newFactorHarness(t, iamv1.FactorUseSignIn)
	alice := signedIn(t, f, "alice", "")
	if confirmed := alice.enrol(t, f); confirmed.State != "ready" || confirmed.RecoveryCodes != nil {
		t.Fatalf("confirmed %+v", confirmed)
	}
	if credential, _ := credentialOf(t, f, "alice", "sax"); credential.Spec.SecondFactor || credential.Status.EnrolledAt == nil {
		t.Fatalf("a sign-in provider makes no second factor: %+v", credential)
	}
	if _, found := credentialOf(t, f, "alice", iamv1.MethodRecovery); found {
		t.Fatal("no recovery codes without a second factor")
	}
}

func TestConfirmKeepsExistingRecoveryCodes(t *testing.T) {
	f := newFactorHarness(t, iamv1.FactorUseSecondFactor)
	alice := signedIn(t, f, "alice", "")
	decode[recoveryAnswer](t, alice.do(t, f, http.MethodPost, "/api/v1/account/totp", nil), http.StatusOK)
	if err := enrolRecovery(f, alice.user); err != nil {
		t.Fatal(err)
	}
	if confirmed := alice.enrol(t, f); confirmed.State != "ready" || confirmed.RecoveryCodes != nil {
		t.Fatalf("confirmed %+v", confirmed)
	}
}

func enrolRecovery(f factorHarness, user *iamv1.User) error {
	_, err := f.registry[iamv1.MethodRecovery].Enroll(context.Background(), *user, methods.Answer{})
	return err
}

func TestAddAndRemoveNeedProof(t *testing.T) {
	f := newFactorHarness(t, iamv1.FactorUseSecondFactor)
	alice := signedIn(t, f, "alice", "")
	refused := func(method string, body any, status int, want string) {
		t.Helper()
		if code := errorOf(t, alice.do(t, f, method, factorPath, body), status); code != want {
			t.Fatalf("%s with %v: %q, want %q", method, body, code, want)
		}
	}
	refused(http.MethodPost, nil, http.StatusForbidden, "proof_required")
	refused(http.MethodPost, map[string]string{"code": "123456"}, http.StatusForbidden, "proof_required")
	refused(http.MethodPost, map[string]string{"password": "not it"}, http.StatusForbidden, methods.FailureInvalidCredentials)
	if _, found := credentialOf(t, f, "alice", "sax"); found || f.addon.Calls() != 0 {
		t.Fatal("without proof nothing happens")
	}
	alice.enrol(t, f)
	refused(http.MethodDelete, nil, http.StatusForbidden, "proof_required")
	refused(http.MethodDelete, map[string]string{"password": "not it"}, http.StatusForbidden, methods.FailureInvalidCredentials)
	if _, found := credentialOf(t, f, "alice", "sax"); !found {
		t.Fatal("the credential must stay")
	}
	if code := errorOf(t, call(t, f.harness, http.MethodPost, factorPath, alice.cookie, "", withPassword), http.StatusForbidden); code != "csrf" {
		t.Fatalf("without CSRF: %q", code)
	}
	if code := errorOf(t, call(t, f.harness, http.MethodPost, factorPath+"/confirm", alice.cookie, "", nil), http.StatusForbidden); code != "csrf" {
		t.Fatalf("confirm without CSRF: %q", code)
	}
}

func TestProofIsATOTPCodeOnceTOTPIsEnrolled(t *testing.T) {
	f := newFactorHarness(t, iamv1.FactorUseSecondFactor)
	alice := signedIn(t, f, "alice", "")
	enrollment := decode[methods.TOTPEnrollment](t, alice.do(t, f, http.MethodPost, "/api/v1/account/totp", nil), http.StatusOK)
	seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(enrollment.Secret)
	if err != nil {
		t.Fatal(err)
	}
	code := func() string {
		return methods.TOTPCode(seed, methods.TOTPStep(time.Now().Add(time.Duration(f.ahead.Load()))))
	}
	decode[recoveryAnswer](t, alice.do(t, f, http.MethodPost, "/api/v1/account/totp/verify", map[string]string{"code": code()}), http.StatusOK)
	// As if it had been set up before this sign-in.
	totp, _ := credentialOf(t, f, "alice", iamv1.MethodTOTP)
	totp.Status.EnrolledAt = &metav1.Time{Time: time.Now().Add(-time.Hour)}
	if err := f.client.Status().Update(context.Background(), &totp); err != nil {
		t.Fatal(err)
	}
	f.ahead.Store(int64(time.Minute))
	if proof := accountOf(t, f.harness, alice.cookie).Proof; proof != "totp" {
		t.Fatalf("proof %q", proof)
	}
	if got := errorOf(t, alice.do(t, f, http.MethodPost, factorPath, withPassword), http.StatusForbidden); got != "proof_required" {
		t.Fatalf("a password is not enough: %q", got)
	}
	if got := errorOf(t, alice.do(t, f, http.MethodPost, factorPath, map[string]string{"code": "000000"}), http.StatusForbidden); got != methods.FailureInvalidCode {
		t.Fatalf("wrong code: %q", got)
	}
	decode[addAnswer](t, alice.do(t, f, http.MethodPost, factorPath, map[string]string{"code": code()}), http.StatusOK)
}

func TestProofOfAnOIDCUserIsARecentSignIn(t *testing.T) {
	f := newFactorHarness(t, iamv1.FactorUseSignIn)
	create(t, f.client, &iamv1.IdentityProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "idp", Namespace: release.SystemNamespace},
		Spec:       iamv1.IdentityProviderSpec{Type: iamv1.IdentityProviderTypeOIDC, OIDC: &iamv1.OIDCProvider{Issuer: "https://idp.example.test", ClientID: "bedrock"}, SecretRef: "idp"},
	})
	alice := upstreamSignedIn(t, f, "idp")
	if proof := accountOf(t, f.harness, alice.cookie).Proof; proof != "session" {
		t.Fatalf("proof %q", proof)
	}
	f.ahead.Store(int64(4 * time.Minute))
	decode[addAnswer](t, alice.do(t, f, http.MethodPost, factorPath, nil), http.StatusOK)
	f.ahead.Store(int64(6 * time.Minute))
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		if code := errorOf(t, alice.do(t, f, method, factorPath, withPassword), http.StatusForbidden); code != "sign_in_again" {
			t.Fatalf("stale session, %s: %q", method, code)
		}
	}
}

func TestProofOfAnLDAPUserGoesToTheDirectory(t *testing.T) {
	f := newFactorHarness(t, iamv1.FactorUseSignIn)
	create(t, f.client, &iamv1.IdentityProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "corp", Namespace: release.SystemNamespace},
		Spec:       iamv1.IdentityProviderSpec{Type: iamv1.IdentityProviderTypeLDAP, LDAP: &iamv1.LDAPProvider{URL: "ldaps://directory.example.test"}, SecretRef: "corp"},
	})
	create(t, f.client, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "corp", Namespace: release.SystemNamespace}})
	alice := upstreamSignedIn(t, f, "corp")
	// The local password of the harness does not count for a directory account.
	if code := errorOf(t, alice.do(t, f, http.MethodPost, factorPath, withPassword), http.StatusForbidden); code != methods.FailureProviderError {
		t.Fatalf("directory down: %q", code)
	}
	if f.taken.Load() != 0 {
		t.Fatal("a directory check holds no argon2 slot")
	}
}

func upstreamSignedIn(t *testing.T, f factorHarness, source string) browser {
	t.Helper()
	user := createUser(t, f.harness, "alice", source)
	user.Status = methods.UpstreamConfirmed(user.Status, time.Now())
	if err := f.client.Status().Update(context.Background(), user); err != nil {
		t.Fatal(err)
	}
	cookie := loginAs(t, f.harness, user)
	return browser{user: user, cookie: cookie, csrf: accountOf(t, f.harness, cookie).CSRF}
}

func TestAddIsRefused(t *testing.T) {
	f := newFactorHarness(t, iamv1.FactorUseSignIn)
	bob := signedIn(t, f, "bob", "")
	if got := factorsOf(t, f, bob); len(got) != 0 {
		t.Fatalf("not a member: %+v", got)
	}
	if code := errorOf(t, bob.do(t, f, http.MethodPost, factorPath, withPassword), http.StatusForbidden); code != "not_allowed" {
		t.Fatalf("not a member: %q", code)
	}
	for _, name := range []string{"missing", "password", "totp", "recovery"} {
		for _, method := range []string{http.MethodPost, http.MethodDelete} {
			if code := errorOf(t, bob.do(t, f, method, "/api/v1/account/factors/"+name, withPassword), http.StatusNotFound); code != "not_found" {
				t.Fatalf("%s %s: %q", method, name, code)
			}
		}
	}
	if _, found := credentialOf(t, f, "bob", iamv1.MethodPassword); !found {
		t.Fatal("the password must stay")
	}
}

func TestAddPassesOnWhatTheUserCanActOn(t *testing.T) {
	f := newFactorHarness(t, iamv1.FactorUseSignIn)
	alice := signedIn(t, f, "alice", "")
	for _, want := range []string{"email_required", "email_taken"} {
		f.addon.Answer(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"error":"` + want + `"}`))
		})
		if code := errorOf(t, alice.do(t, f, http.MethodPost, factorPath, withPassword), http.StatusUnprocessableEntity); code != want {
			t.Fatalf("%q, want %q", code, want)
		}
	}
}

func TestNoAddOnCallHoldsAnArgon2Slot(t *testing.T) {
	f := newFactorHarness(t, iamv1.FactorUseSignIn, iamv1.FactorUseSecondFactor)
	alice := signedIn(t, f, "alice", "")
	var held atomic.Int64
	f.addon.Answer(func(w http.ResponseWriter, r *http.Request) {
		held.Add(f.slots.Load())
		f.addon.Serve(w, r)
	})
	alice.enrol(t, f)
	noContent(t, alice.do(t, f, http.MethodDelete, factorPath, withPassword))
	if held.Load() != 0 || f.slots.Load() != 0 {
		t.Fatalf("slots held during a call: %d, afterwards: %d", held.Load(), f.slots.Load())
	}
	// The password of the add and of the remove, and the recovery codes.
	if f.taken.Load() != 3 {
		t.Fatalf("slots taken %d", f.taken.Load())
	}
}

func TestRemoveAFactorWhileTheAddOnIsDown(t *testing.T) {
	f := newFactorHarness(t, iamv1.FactorUseSignIn, iamv1.FactorUseSecondFactor)
	alice := signedIn(t, f, "alice", "")
	alice.enrol(t, f)
	first, _ := credentialOf(t, f, "alice", "sax")
	f.addon.Answer(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	if code := errorOf(t, alice.do(t, f, http.MethodPost, factorPath, withPassword), http.StatusServiceUnavailable); code != "factor_unavailable" {
		t.Fatalf("add while down: %q", code)
	}
	noContent(t, alice.do(t, f, http.MethodDelete, factorPath, withPassword))
	if _, found := credentialOf(t, f, "alice", "sax"); found {
		t.Fatal("the credential must be gone")
	}
	if _, found := credentialOf(t, f, "alice", iamv1.MethodRecovery); found {
		t.Fatal("no second factor is left, so the recovery codes go")
	}
	f.addon.Answer(nil)
	alice.add(t, f)
	if second, _ := credentialOf(t, f, "alice", "sax"); second.UID == first.UID {
		t.Fatal("adding again must give a new subject")
	}
	noContent(t, alice.do(t, f, http.MethodDelete, factorPath, withPassword))
	if subjects := f.addon.Subjects(); len(subjects) != 1 {
		t.Fatalf("the add-on must forget the removed subject, and only that one: %v", subjects)
	}
}

func TestTheLastRequiredFactorStays(t *testing.T) {
	f := newFactorHarness(t, iamv1.FactorUseSecondFactor)
	alice := signedIn(t, f, "alice", "")
	alice.add(t, f)
	requireEveryone(t, f)
	// A pending factor is none, so it can always go.
	noContent(t, alice.do(t, f, http.MethodDelete, factorPath, withPassword))
	alice.enrol(t, f)
	if code := errorOf(t, alice.do(t, f, http.MethodDelete, factorPath, withPassword), http.StatusConflict); code != "second_factor_required" {
		t.Fatalf("last factor: %q", code)
	}
	if _, found := credentialOf(t, f, "alice", "sax"); !found {
		t.Fatal("the credential must stay")
	}
}

// A factor of a deleted provider still demands a second factor, so the user
// must be able to see it and, when another one works, to remove it.
func TestAFactorOfADeletedProvider(t *testing.T) {
	f := newFactorHarness(t, iamv1.FactorUseSecondFactor)
	alice := signedIn(t, f, "alice", "")
	alice.enrol(t, f)
	if err := f.client.Delete(context.Background(), &iamv1.FactorProvider{ObjectMeta: metav1.ObjectMeta{Name: "sax", Namespace: release.SystemNamespace}}); err != nil {
		t.Fatal(err)
	}
	if got := factorsOf(t, f, alice); !slices.Equal(got, []factorView{{Name: "sax", DisplayName: "sax", Enrolled: true}}) {
		t.Fatalf("factors %+v", got)
	}
	noContent(t, alice.do(t, f, http.MethodDelete, factorPath, withPassword))
}

func TestTOTPNextToAnOutsideFactorNeedsProof(t *testing.T) {
	f := newFactorHarness(t, iamv1.FactorUseSecondFactor)
	alice := signedIn(t, f, "alice", "")
	alice.enrol(t, f)
	if code := errorOf(t, alice.do(t, f, http.MethodPost, "/api/v1/account/totp", nil), http.StatusForbidden); code != "proof_required" {
		t.Fatalf("no proof: %q", code)
	}
	if code := errorOf(t, alice.do(t, f, http.MethodPost, "/api/v1/account/totp", map[string]string{"password": "not it"}), http.StatusForbidden); code != methods.FailureInvalidCredentials {
		t.Fatalf("wrong proof: %q", code)
	}
	if _, found := credentialOf(t, f, "alice", iamv1.MethodTOTP); found {
		t.Fatal("no TOTP without proof")
	}
	decode[methods.TOTPEnrollment](t, alice.do(t, f, http.MethodPost, "/api/v1/account/totp", withPassword), http.StatusOK)
}

// A TOTP setup that began without proof must not be finished once an outside
// second factor exists.
func TestConfirmDropsAPendingTOTP(t *testing.T) {
	f := newFactorHarness(t, iamv1.FactorUseSecondFactor)
	alice := signedIn(t, f, "alice", "")
	decode[methods.TOTPEnrollment](t, alice.do(t, f, http.MethodPost, "/api/v1/account/totp", nil), http.StatusOK)
	alice.enrol(t, f)
	if _, found := credentialOf(t, f, "alice", iamv1.MethodTOTP); found {
		t.Fatal("the pending TOTP must be gone")
	}
}

func TestAStaleCredentialIsReplaced(t *testing.T) {
	f := newFactorHarness(t, iamv1.FactorUseSignIn)
	alice := signedIn(t, f, "alice", "")
	stale := &iamv1.Credential{
		ObjectMeta: metav1.ObjectMeta{
			Name: "alice-sax", Namespace: release.SystemNamespace,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: iamv1.GroupVersion.String(), Kind: "User", Name: "alice", UID: "of-an-earlier-alice"}},
		},
		Spec: iamv1.CredentialSpec{UserRef: "alice", Method: "sax"},
	}
	create(t, f.client, stale)
	if code := errorOf(t, alice.do(t, f, http.MethodPost, factorPath+"/confirm", nil), http.StatusNotFound); code != "not_found" {
		t.Fatalf("confirm of a stale credential: %q", code)
	}
	alice.add(t, f)
	if credential, _ := credentialOf(t, f, "alice", "sax"); credential.UID == stale.UID || credential.OwnerReferences[0].UID != alice.user.UID {
		t.Fatalf("credential %+v", credential)
	}
}

// A session alone can set up TOTP, so that TOTP is no proof for this session.
func TestTOTPOfTheSessionIsNoProof(t *testing.T) {
	f := newFactorHarness(t, iamv1.FactorUseSignIn)
	alice := signedIn(t, f, "alice", "")
	enrollment := decode[methods.TOTPEnrollment](t, alice.do(t, f, http.MethodPost, "/api/v1/account/totp", nil), http.StatusOK)
	seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(enrollment.Secret)
	if err != nil {
		t.Fatal(err)
	}
	step := methods.TOTPStep(time.Now())
	decode[recoveryAnswer](t, alice.do(t, f, http.MethodPost, "/api/v1/account/totp/verify", map[string]string{"code": methods.TOTPCode(seed, step)}), http.StatusOK)
	if proof := accountOf(t, f.harness, alice.cookie).Proof; proof != "password" {
		t.Fatalf("proof %q", proof)
	}
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		if code := errorOf(t, alice.do(t, f, method, factorPath, map[string]string{"code": methods.TOTPCode(seed, step+1)}), http.StatusForbidden); code != "proof_required" {
			t.Fatalf("%s: %q", method, code)
		}
	}
	if _, found := credentialOf(t, f, "alice", "sax"); found {
		t.Fatal("a session alone must add nothing")
	}
}

// secondProvider adds sox, a second factor next to sax, and enrols both.
func secondProvider(t *testing.T, f factorHarness, b browser) {
	t.Helper()
	provider := factortest.Provider("sox", "ops")
	provider.Spec.Uses = []string{iamv1.FactorUseSecondFactor}
	create(t, f.client, provider)
	b.enrol(t, f)
	decode[addAnswer](t, b.do(t, f, http.MethodPost, "/api/v1/account/factors/sox", withPassword), http.StatusOK)
	f.addon.Approve()
	decode[confirmAnswer](t, b.do(t, f, http.MethodPost, "/api/v1/account/factors/sox/confirm", nil), http.StatusOK)
}

// held sends a request whose body follows only after meanwhile, which runs
// when the server waits for the body.
func held(t *testing.T, f factorHarness, b browser, method, path string, meanwhile func()) *http.Response {
	t.Helper()
	body, send := io.Pipe()
	waiting := make(chan struct{})
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{Got100Continue: func() { close(waiting) }})
	req, err := http.NewRequestWithContext(ctx, method, f.server.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Expect", "100-continue")
	req.Header.Set("X-CSRF-Token", b.csrf)
	req.AddCookie(&http.Cookie{Name: login.CookieSession, Value: b.cookie})
	transport := f.server.Client().Transport.(*http.Transport).Clone()
	transport.ExpectContinueTimeout = time.Minute
	t.Cleanup(transport.CloseIdleConnections)
	answers := make(chan *http.Response, 1)
	go func() {
		resp, err := (&http.Client{Transport: transport}).Do(req)
		if err != nil {
			t.Error(err)
		}
		answers <- resp
	}()
	select {
	case <-waiting:
	case <-time.After(30 * time.Second):
		t.Fatal("the server never asked for the body")
	}
	meanwhile()
	if err := json.NewEncoder(send).Encode(withPassword); err != nil {
		t.Fatal(err)
	}
	_ = send.Close()
	resp := <-answers
	if resp == nil {
		t.FailNow()
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func TestAHeldBodyDoesNotRemoveTheLastFactor(t *testing.T) {
	for _, other := range []string{"/api/v1/account/totp", "/api/v1/account/factors/sox"} {
		t.Run(path.Base(other), func(t *testing.T) {
			f := newFactorHarness(t, iamv1.FactorUseSecondFactor)
			alice := signedIn(t, f, "alice", "")
			if path.Base(other) == "totp" {
				enrollTOTP(t, f.harness, alice.cookie, alice.csrf)
				alice.enrol(t, f)
			} else {
				secondProvider(t, f, alice)
			}
			requireEveryone(t, f)
			resp := held(t, f, alice, http.MethodDelete, factorPath, func() {
				var body any
				if path.Base(other) != "totp" {
					body = withPassword
				}
				noContent(t, alice.do(t, f, http.MethodDelete, other, body))
			})
			if code := errorOf(t, resp, http.StatusConflict); code != "second_factor_required" {
				t.Fatalf("last factor: %q", code)
			}
			if _, found := credentialOf(t, f, "alice", "sax"); !found {
				t.Fatal("the credential must stay")
			}
		})
	}
}

func TestAHeldBodyDoesNotReplaceTOTP(t *testing.T) {
	f := newFactorHarness(t, iamv1.FactorUseSecondFactor)
	alice := signedIn(t, f, "alice", "")
	alice.enrol(t, f)
	resp := held(t, f, alice, http.MethodPost, "/api/v1/account/totp", func() {
		enrollment := decode[methods.TOTPEnrollment](t, alice.do(t, f, http.MethodPost, "/api/v1/account/totp", withPassword), http.StatusOK)
		seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(enrollment.Secret)
		if err != nil {
			t.Fatal(err)
		}
		code := methods.TOTPCode(seed, methods.TOTPStep(time.Now()))
		decode[recoveryAnswer](t, alice.do(t, f, http.MethodPost, "/api/v1/account/totp/verify", map[string]string{"code": code}), http.StatusOK)
	})
	if code := errorOf(t, resp, http.StatusConflict); code != "already_enrolled" {
		t.Fatalf("held setup: %q", code)
	}
	if totp, found := credentialOf(t, f, "alice", iamv1.MethodTOTP); !found || totp.Status.EnrolledAt == nil {
		t.Fatal("TOTP must stay")
	}
}

func TestOneRemovalAtATime(t *testing.T) {
	f := newFactorHarness(t, iamv1.FactorUseSecondFactor)
	alice := signedIn(t, f, "alice", "")
	secondProvider(t, f, alice)
	requireEveryone(t, f)
	// The second removal arrives while the first one has not deleted yet.
	var second []string
	hook := func() {
		for _, path := range []string{"/api/v1/account/factors/sox", "/api/v1/account/totp"} {
			second = append(second, errorOf(t, alice.do(t, f, http.MethodDelete, path, withPassword), http.StatusConflict))
		}
	}
	f.onSettings.Store(&hook)
	noContent(t, alice.do(t, f, http.MethodDelete, factorPath, withPassword))
	if !slices.Equal(second, []string{"conflict", "conflict"}) {
		t.Fatalf("at the same time: %v", second)
	}
	var user iamv1.User
	if !exists(t, f.client, &user, "alice") || user.Annotations[iamv1.AnnotationFactorRemoval] != "" {
		t.Fatalf("the lock must be released: %v", user.Annotations)
	}
	if code := errorOf(t, alice.do(t, f, http.MethodDelete, "/api/v1/account/factors/sox", withPassword), http.StatusConflict); code != "second_factor_required" {
		t.Fatalf("afterwards: %q", code)
	}
}

// A replica that died in a removal must not lock the user out of removing.
func TestAnOldRemovalLockRunsOut(t *testing.T) {
	f := newFactorHarness(t, iamv1.FactorUseSignIn)
	alice := signedIn(t, f, "alice", "")
	alice.enrol(t, f)
	var user iamv1.User
	if !exists(t, f.client, &user, "alice") {
		t.Fatal("no user")
	}
	metav1.SetMetaDataAnnotation(&user.ObjectMeta, iamv1.AnnotationFactorRemoval, time.Now().Add(20*time.Second).UTC().Format(time.RFC3339Nano))
	if err := f.client.Update(context.Background(), &user); err != nil {
		t.Fatal(err)
	}
	if code := errorOf(t, alice.do(t, f, http.MethodDelete, factorPath, withPassword), http.StatusConflict); code != "conflict" {
		t.Fatalf("locked: %q", code)
	}
	f.ahead.Store(int64(time.Minute))
	noContent(t, alice.do(t, f, http.MethodDelete, factorPath, withPassword))
}

// createdFirst creates every object once before the call that asks for it, as
// a second add at the same time does.
type createdFirst struct{ client.Client }

func (c createdFirst) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if err := c.Client.Create(ctx, obj.DeepCopyObject().(client.Object), opts...); err != nil {
		return err
	}
	return c.Client.Create(ctx, obj, opts...)
}

func TestTwoFirstAddsShareTheCredential(t *testing.T) {
	f := newFactorHarness(t, iamv1.FactorUseSignIn)
	alice := signedIn(t, f, "alice", "")
	got, err := pendingFactor(context.Background(), Deps{Client: createdFirst{f.client}}, *alice.user, *factortest.Provider("sax", "ops"))
	if err != nil {
		t.Fatal(err)
	}
	if stored, _ := credentialOf(t, f, "alice", "sax"); got.UID == "" || got.UID != stored.UID {
		t.Fatalf("credential %q, stored %q", got.UID, stored.UID)
	}
}
