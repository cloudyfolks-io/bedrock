package account

import (
	"context"
	"net/http"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/factor/factortest"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// enrollOutsideFactor gives the user the second factor of the provider sax.
func enrollOutsideFactor(t *testing.T, h harness, user *iamv1.User) {
	t.Helper()
	credential := &iamv1.Credential{
		ObjectMeta: metav1.ObjectMeta{
			Name: iamv1.CredentialName(user.Name, "sax"), Namespace: release.SystemNamespace,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: iamv1.GroupVersion.String(), Kind: "User", Name: user.Name, UID: user.UID}},
		},
		Spec: iamv1.CredentialSpec{UserRef: user.Name, Method: "sax", SecondFactor: true},
	}
	create(t, h.client, credential)
	now := metav1.Now()
	credential.Status.EnrolledAt = &now
	if err := h.client.Status().Update(context.Background(), credential); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveTOTPBesideAnOutsideFactor(t *testing.T) {
	h := newHarness(t)
	alice := createUser(t, h, "alice", "")
	cookie := loginAs(t, h, alice)
	csrf := accountOf(t, h, cookie).CSRF
	enrollTOTP(t, h, cookie, csrf)
	enrollOutsideFactor(t, h, alice)
	create(t, h.client, &iamv1.Group{
		ObjectMeta: metav1.ObjectMeta{Name: "ops", Namespace: release.SystemNamespace},
		Spec:       iamv1.GroupSpec{Members: []string{"alice"}, RequireSecondFactor: true},
	})
	// The provider of the factor is not there, so nothing is left to confirm with.
	if code := errorOf(t, call(t, h, http.MethodDelete, "/api/v1/account/totp", cookie, csrf, nil), http.StatusConflict); code != "second_factor_required" {
		t.Fatalf("no usable factor: %q", code)
	}
	provider := factortest.Provider("sax")
	provider.Spec.Uses = []string{iamv1.FactorUseSecondFactor}
	create(t, h.client, provider)
	noContent(t, call(t, h, http.MethodDelete, "/api/v1/account/totp", cookie, csrf, nil))
	if exists(t, h.client, &iamv1.Credential{}, iamv1.CredentialName("alice", iamv1.MethodTOTP)) {
		t.Fatal("the TOTP credential must be gone")
	}
	if !exists(t, h.client, &iamv1.Credential{}, iamv1.CredentialName("alice", iamv1.MethodRecovery)) {
		t.Fatal("the recovery codes must stay")
	}
}

func TestNewRecoveryCodesWithAnOutsideFactor(t *testing.T) {
	h := newHarness(t)
	alice := createUser(t, h, "alice", "")
	cookie := loginAs(t, h, alice)
	csrf := accountOf(t, h, cookie).CSRF
	enrollOutsideFactor(t, h, alice)
	codes := decode[recoveryAnswer](t, call(t, h, http.MethodPost, "/api/v1/account/recovery-codes", cookie, csrf, nil), http.StatusOK).RecoveryCodes
	if len(codes) != 10 {
		t.Fatalf("recovery codes %v", codes)
	}
}

// The Credential alone makes the sign-in ask for a second factor.
func TestRemoveTOTPBesideAnOutsideFactorWithoutAPolicy(t *testing.T) {
	h := newHarness(t)
	rita := createUser(t, h, "rita", "")
	cookie := loginAs(t, h, rita)
	csrf := accountOf(t, h, cookie).CSRF
	enrollTOTP(t, h, cookie, csrf)
	enrollOutsideFactor(t, h, rita)
	if code := errorOf(t, call(t, h, http.MethodDelete, "/api/v1/account/totp", cookie, csrf, nil), http.StatusConflict); code != "second_factor_required" {
		t.Fatalf("no usable factor: %q", code)
	}
	if !exists(t, h.client, &iamv1.Credential{}, iamv1.CredentialName("rita", iamv1.MethodTOTP)) {
		t.Fatal("the TOTP credential must stay")
	}
}
