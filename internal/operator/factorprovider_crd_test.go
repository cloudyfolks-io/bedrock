package operator

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

func factorProvider(name string, change ...func(*iamv1.FactorProviderSpec)) *iamv1.FactorProvider {
	provider := &iamv1.FactorProvider{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: iamv1.FactorProviderSpec{
			DisplayName: "sAxess Pro",
			Service:     iamv1.FactorService{Namespace: "saxess", Name: "saxess", Port: 8443},
			Uses:        []string{iamv1.FactorUseSignIn},
			Groups:      []string{iamv1.GroupAdmins},
		},
	}
	for _, apply := range change {
		apply(&provider.Spec)
	}
	return provider
}

func TestFactorProviderValidation(t *testing.T) {
	c, _ := StartTestEnv(t)

	createValid(t, c, factorProvider("saxess"))
	createValid(t, c, factorProvider("duo2", func(s *iamv1.FactorProviderSpec) {
		s.Uses, s.Groups = []string{iamv1.FactorUseSecondFactor}, nil
	}))
	createValid(t, c, factorProvider("both", func(s *iamv1.FactorProviderSpec) {
		s.Uses = []string{iamv1.FactorUseSignIn, iamv1.FactorUseSecondFactor}
	}))

	for _, name := range []string{"my-factor", "a", "1factor", "a.b", strings.Repeat("a", 22)} {
		createInvalid(t, c, factorProvider(name), "name is 2 to 21")
	}
	for _, name := range []string{"password", "totp", "recovery", "ldap", "oidc", "webauthn", "mfa", "otp", "hwk", "pwd"} {
		createInvalid(t, c, factorProvider(name), "name is reserved")
	}

	cases := []struct {
		name, want string
		change     func(*iamv1.FactorProviderSpec)
	}{
		{"nogroups", "groups is required", func(s *iamv1.FactorProviderSpec) { s.Groups = nil }},
		{"nodisplay", "spec.displayName", func(s *iamv1.FactorProviderSpec) { s.DisplayName = "" }},
		{"longdisplay", "spec.displayName", func(s *iamv1.FactorProviderSpec) { s.DisplayName = strings.Repeat("a", 65) }},
		{"nouses", "spec.uses", func(s *iamv1.FactorProviderSpec) { s.Uses = []string{} }},
		{"baduse", "spec.uses", func(s *iamv1.FactorProviderSpec) { s.Uses = []string{"login"} }},
		{"twice", "spec.uses", func(s *iamv1.FactorProviderSpec) {
			s.Uses = []string{iamv1.FactorUseSignIn, iamv1.FactorUseSignIn}
		}},
		{"nonamespace", "spec.service.namespace", func(s *iamv1.FactorProviderSpec) { s.Service.Namespace = "" }},
		{"urlnamespace", "spec.service.namespace", func(s *iamv1.FactorProviderSpec) { s.Service.Namespace = "a.example.com" }},
		{"urlname", "spec.service.name", func(s *iamv1.FactorProviderSpec) { s.Service.Name = "evil.example.com/x" }},
		{"noport", "spec.service.port", func(s *iamv1.FactorProviderSpec) { s.Service.Port = 0 }},
		{"highport", "spec.service.port", func(s *iamv1.FactorProviderSpec) { s.Service.Port = 65536 }},
	}
	for _, tc := range cases {
		createInvalid(t, c, factorProvider(tc.name, tc.change), tc.want)
	}

	var list iamv1.FactorProviderList
	if err := c.List(context.Background(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 3 {
		t.Fatalf("want the 3 valid providers, got %d", len(list.Items))
	}
}
