package policy

import (
	"reflect"
	"testing"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

func group(name string, members []string, requireSecondFactor bool) iamv1.Group {
	g := iamv1.Group{Spec: iamv1.GroupSpec{Members: members, RequireSecondFactor: requireSecondFactor}}
	g.Name = name
	return g
}

func TestEffectiveGroups(t *testing.T) {
	user := iamv1.User{Spec: iamv1.UserSpec{Groups: []string{"editors", "editors"}}}
	user.Name = "alice"
	groups := []iamv1.Group{
		group("editors", nil, false),
		group("viewers", []string{"alice"}, false),
		group("billing", []string{"bob"}, false),
	}
	got := EffectiveGroups(user, groups)
	want := []string{"editors", "viewers"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("EffectiveGroups = %v, want %v", got, want)
	}
}

// A scope group gives a role in one project. No user takes it by its name.
func TestEffectiveGroupsDropScopeGroups(t *testing.T) {
	user := iamv1.User{Spec: iamv1.UserSpec{Groups: []string{"scope:acme-web:owner", "editors", "scope:"}}}
	user.Name = "alice"
	groups := []iamv1.Group{group("scope:acme-web:viewer", []string{"alice"}, false), group("scoped", []string{"alice"}, false)}
	if got, want := EffectiveGroups(user, groups), []string{"editors", "scoped"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("EffectiveGroups = %v, want %v", got, want)
	}
}

func TestSecondFactorRequired(t *testing.T) {
	user := iamv1.User{Spec: iamv1.UserSpec{Groups: []string{"staff"}}}
	user.Name = "alice"
	requiringGroups := []iamv1.Group{group("staff", nil, true)}
	plainGroups := []iamv1.Group{group("staff", nil, false)}
	requiringClient := iamv1.OAuthClient{Spec: iamv1.OAuthClientSpec{RequireSecondFactor: true}}
	plainClient := iamv1.OAuthClient{}
	cases := []struct {
		name     string
		settings Settings
		groups   []iamv1.Group
		client   iamv1.OAuthClient
		want     bool
	}{
		{"setting forces it", Settings{RequireSecondFactor: true}, plainGroups, plainClient, true},
		{"group forces it", Settings{}, requiringGroups, plainClient, true},
		{"client forces it", Settings{}, plainGroups, requiringClient, true},
		{"none of the three", Settings{}, plainGroups, plainClient, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := SecondFactorRequired(c.settings, user, c.groups, c.client); got != c.want {
				t.Fatalf("SecondFactorRequired() = %v, want %v", got, c.want)
			}
		})
	}
}

func TestSecondFactorSatisfied(t *testing.T) {
	cases := map[string]struct {
		amr  []string
		want bool
	}{
		"otp satisfies":      {[]string{"pwd", "otp"}, true},
		"mfa satisfies":      {[]string{"mfa"}, true},
		"hwk satisfies":      {[]string{"fed", "hwk"}, true},
		"pwd alone does not": {[]string{"pwd"}, false},
		"fed alone does not": {[]string{"fed"}, false},
		"empty does not":     {nil, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if got := SecondFactorSatisfied(c.amr); got != c.want {
				t.Fatalf("SecondFactorSatisfied(%v) = %v, want %v", c.amr, got, c.want)
			}
		})
	}
}

func TestMapGroups(t *testing.T) {
	mapping := []iamv1.GroupMapping{
		{External: "CN=Ops", Group: "operators"},
		{External: "CN=Dev", Group: "developers"},
		{External: "CN=QA", Group: "developers"},
	}
	got := MapGroups(mapping, []string{"CN=Dev", "CN=Unknown", "CN=QA", "CN=Ops"})
	want := []string{"developers", "operators"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("MapGroups = %v, want %v", got, want)
	}
	if got := MapGroups(mapping, nil); len(got) != 0 {
		t.Fatalf("MapGroups(nil) = %v, want empty", got)
	}
}

func TestServiceAccountGroups(t *testing.T) {
	system := iamv1.ServiceAccount{Spec: iamv1.ServiceAccountSpec{Groups: []string{"ops", "scope:acme-web:owner"}, Role: "owner"}}
	system.Namespace = "bedrock-system"
	if got, want := ServiceAccountGroups(system), []string{"ops"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("in bedrock-system: %v, want %v", got, want)
	}
	project := iamv1.ServiceAccount{Spec: iamv1.ServiceAccountSpec{Groups: []string{iamv1.GroupAdmins}, Role: "viewer"}}
	project.Namespace = "acme-web"
	if got, want := ServiceAccountGroups(project), []string{"scope:acme-web:viewer"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("in a project: %v, want %v", got, want)
	}
}
