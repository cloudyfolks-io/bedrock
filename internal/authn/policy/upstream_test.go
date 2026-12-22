package policy

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

func TestUpstreamRefused(t *testing.T) {
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	user := func(source string, status metav1.ConditionStatus, age time.Duration) iamv1.User {
		u := iamv1.User{Spec: iamv1.UserSpec{Source: source}}
		if status != "" {
			u.Status.Conditions = []metav1.Condition{{Type: iamv1.ConditionUpstreamActive, Status: status}}
		}
		if age >= 0 {
			u.Status.UpstreamVerifiedAt = &metav1.Time{Time: now.Add(-age)}
		}
		return u
	}
	provider := func(limit string) *iamv1.IdentityProvider {
		return &iamv1.IdentityProvider{Spec: iamv1.IdentityProviderSpec{MaxUnverified: limit}}
	}
	cases := []struct {
		name     string
		user     iamv1.User
		provider *iamv1.IdentityProvider
		want     bool
	}{
		{"a local user needs no provider", user("", "", -1), nil, false},
		{"confirmed just now", user("corp", metav1.ConditionTrue, 0), provider(""), false},
		{"at the default limit, which the record can lag behind", user("corp", metav1.ConditionTrue, 24*time.Hour), provider(""), false},
		{"past the default limit", user("corp", metav1.ConditionTrue, 25*time.Hour), provider(""), true},
		{"past a shorter limit", user("corp", metav1.ConditionTrue, 2*time.Hour+5*time.Minute), provider("2h"), true},
		{"inside a longer limit", user("corp", metav1.ConditionTrue, 71*time.Hour), provider("72h"), false},
		{"no limit", user("corp", metav1.ConditionTrue, 10000*time.Hour), provider("0s"), false},
		{"no limit and never confirmed", user("corp", "", -1), provider("0s"), false},
		{"never confirmed", user("corp", "", -1), provider(""), true},
		{"rejected", user("corp", metav1.ConditionFalse, 0), provider(""), true},
		{"rejected without a limit", user("corp", metav1.ConditionFalse, 0), provider("0s"), true},
		{"the provider is gone", user("corp", metav1.ConditionTrue, 0), nil, true},
		{"the provider is disabled", user("corp", metav1.ConditionTrue, 0), &iamv1.IdentityProvider{Spec: iamv1.IdentityProviderSpec{Disabled: true}}, true},
		{"the provider is disabled, without a limit", user("corp", metav1.ConditionTrue, 0), &iamv1.IdentityProvider{Spec: iamv1.IdentityProviderSpec{Disabled: true, MaxUnverified: "0s"}}, true},
	}
	for _, tc := range cases {
		if got := UpstreamRefused(tc.user, tc.provider, now); got != tc.want {
			t.Errorf("%s: refused = %t, want %t", tc.name, got, tc.want)
		}
	}
}

func TestUpstreamSlack(t *testing.T) {
	for limit, want := range map[time.Duration]time.Duration{
		0:                time.Hour,
		30 * time.Minute: 75 * time.Second,
		12 * time.Hour:   30 * time.Minute,
		720 * time.Hour:  time.Hour,
	} {
		if got := UpstreamSlack(limit); got != want {
			t.Errorf("UpstreamSlack(%s) = %s, want %s", limit, got, want)
		}
	}
}
