package login

import (
	"testing"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

const testConsoleRedirect = "https://console.example.test/oauth/callback"

func consoleClientSpec() iamv1.OAuthClientSpec {
	return iamv1.OAuthClientSpec{
		ClientID: "bedrock-console", Public: true,
		RedirectURIs: []string{testConsoleRedirect, "https://console.example.test/other"},
		GrantTypes:   []string{iamv1.GrantAuthorizationCode},
	}
}

func consoleRequestSpec() iamv1.AuthRequestSpec {
	return iamv1.AuthRequestSpec{
		ClientID: "bedrock-console", RedirectURI: testConsoleRedirect,
		ResponseType: "code", CodeChallenge: "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM", CodeChallengeMethod: "S256",
	}
}

func TestOutsideMethodsNeedTheExactConsoleAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*iamv1.AuthRequestSpec, *iamv1.OAuthClientSpec)
	}{
		{"console", nil},
		{"cli", func(r *iamv1.AuthRequestSpec, _ *iamv1.OAuthClientSpec) { r.ClientID = "bedrock-cli" }},
		{"other registered redirect", func(r *iamv1.AuthRequestSpec, c *iamv1.OAuthClientSpec) { r.RedirectURI = c.RedirectURIs[1] }},
		{"unregistered redirect", func(_ *iamv1.AuthRequestSpec, c *iamv1.OAuthClientSpec) { c.RedirectURIs = nil }},
		{"device", func(r *iamv1.AuthRequestSpec, _ *iamv1.OAuthClientSpec) { r.DeviceRequest = "device" }},
		{"no code", func(r *iamv1.AuthRequestSpec, _ *iamv1.OAuthClientSpec) { r.ResponseType = "token" }},
		{"plain", func(r *iamv1.AuthRequestSpec, _ *iamv1.OAuthClientSpec) { r.CodeChallengeMethod = "plain" }},
		{"invalid PKCE", func(r *iamv1.AuthRequestSpec, _ *iamv1.OAuthClientSpec) { r.CodeChallenge = "abc" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, oauth := consoleRequestSpec(), consoleClientSpec()
			if tc.change != nil {
				tc.change(&req, &oauth)
			}
			if got := consoleAuthorization("bedrock-console", testConsoleRedirect, req, oauth); got != (tc.change == nil) {
				t.Fatalf("eligible=%t", got)
			}
		})
	}
}
