package login

import (
	"reflect"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/factor/factortest"
	"github.com/cloudyfolks-io/bedrock/internal/authn/methods"
)

func factorFacts() Facts {
	return Facts{Factors: []iamv1.FactorProvider{*factortest.Provider("sax", "ops")}}
}

func TestStartOffersTheOutsideMethods(t *testing.T) {
	got := Start(factorFacts()).Challenge.SignInMethods
	want := []methods.FactorChoice{{Name: "sax", DisplayName: "Phone sax"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}

func TestAFactorStartWaitsWithoutAPrimary(t *testing.T) {
	expiresAt := metav1.NewTime(time.Date(2026, 12, 23, 10, 2, 0, 0, time.UTC))
	wait := iamv1.LoginFactor{Method: "sax", Challenge: "c", Subject: "s", Code: "0042", ExpiresAt: expiresAt}
	step := AfterFactorStart("alice", wait, factorFacts())
	if !reflect.DeepEqual(step.State, iamv1.LoginState{Step: methods.ChallengeFactor, Username: "alice", Factor: &wait}) {
		t.Fatalf("state %+v", step.State)
	}
	want := methods.Challenge{Type: methods.ChallengeFactor, Username: "alice", Factor: &methods.FactorChallenge{
		Name: "sax", DisplayName: "Phone sax", Code: "0042", ExpiresAt: expiresAt.Time,
	}}
	if !reflect.DeepEqual(step.Challenge, want) {
		t.Fatalf("challenge %+v", step.Challenge)
	}
	if resumed := resume(step.State, factorFacts()); !reflect.DeepEqual(resumed, step) {
		t.Fatalf("resumed %+v", resumed)
	}
}

func TestAnOutsidePrimaryKeepsItsCredential(t *testing.T) {
	approved := iamv1.LoginState{
		Step: methods.ChallengeFactor, Username: "alice", Primary: "sax", PrimaryCredential: "uid",
		Factor: &iamv1.LoginFactor{Method: "sax"},
	}
	result := methods.Result{Subject: &methods.Subject{User: iamv1.User{ObjectMeta: metav1.ObjectMeta{Name: "alice"}}, AMR: []string{"sax"}}}
	user := &iamv1.User{ObjectMeta: metav1.ObjectMeta{Name: "alice"}}
	for _, tc := range []struct {
		name  string
		facts Facts
		step  string
	}{
		{"nothing more", Facts{User: user}, methods.ChallengeDone},
		{"totp enrolled", Facts{User: user, Enrolled: []string{"sax", iamv1.MethodTOTP}}, methods.ChallengeTOTP},
		{"second factor required", Facts{User: user, Client: iamv1.OAuthClient{Spec: iamv1.OAuthClientSpec{RequireSecondFactor: true}}}, methods.ChallengeTOTPEnroll},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step := AfterMethod(approved, "sax", result, tc.facts)
			if step.State.Step != tc.step || step.State.PrimaryCredential != "uid" || step.State.Primary != "sax" || step.State.Factor != nil {
				t.Fatalf("state %+v", step.State)
			}
			if tc.step == methods.ChallengeDone {
				return
			}
			after := AfterMethod(step.State, iamv1.MethodTOTP, result, tc.facts)
			if after.State.PrimaryCredential != "uid" || after.State.Factor != nil {
				t.Fatalf("after totp %+v", after.State)
			}
		})
	}
}
