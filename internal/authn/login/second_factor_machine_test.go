package login

import (
	"testing"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/factor/factortest"
	"github.com/cloudyfolks-io/bedrock/internal/authn/methods"
	"github.com/cloudyfolks-io/bedrock/internal/authn/policy"
)

func TestTheSecondFactorStep(t *testing.T) {
	sax := *factortest.Provider("sax")
	alice := localUser("alice")
	required := policy.Settings{RequireSecondFactor: true}
	totp := []string{iamv1.MethodTOTP}
	for _, tc := range []struct {
		name  string
		facts Facts
		want  string
	}{
		{"an outside factor alone", Facts{User: alice, SecondMethods: []string{"sax"}, SecondFactors: []iamv1.FactorProvider{sax}}, methods.ChallengeFactor},
		{"an outside factor that cannot confirm now", Facts{User: alice, SecondMethods: []string{"sax"}}, methods.ChallengeFactor},
		{"and one that policy requires", Facts{User: alice, Settings: required, SecondMethods: []string{"sax"}}, methods.ChallengeFactor},
		{"TOTP beside it", Facts{User: alice, Enrolled: totp, SecondMethods: []string{"sax"}, SecondFactors: []iamv1.FactorProvider{sax}}, methods.ChallengeTOTP},
		{"nothing enrolled", Facts{User: alice, Settings: required}, methods.ChallengeTOTPEnroll},
		{"nothing required", Facts{User: alice}, methods.ChallengeDone},
	} {
		if step := afterPassword(t, tc.facts); step.Challenge.Type != tc.want {
			t.Fatalf("%s: %+v", tc.name, step.Challenge)
		}
	}
}

func TestAnUpstreamSecondFactorCoversAnOutsideOne(t *testing.T) {
	facts := Facts{User: localUser("alice"), SecondMethods: []string{"sax"}}
	state := iamv1.LoginState{Primary: iamv1.MethodOIDC}
	if got := Required(facts, state, []string{"mfa"}); got != nil {
		t.Fatalf("required %v", got)
	}
	if got := Required(facts, state, nil); len(got) != 1 {
		t.Fatalf("required %v", got)
	}
}
