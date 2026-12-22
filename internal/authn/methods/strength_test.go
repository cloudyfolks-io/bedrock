package methods

import (
	"errors"
	"strings"
	"testing"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
)

func TestCheckPassword(t *testing.T) {
	alice := v1alpha1.User{Spec: v1alpha1.UserSpec{Username: "alice", Email: "A.Smith@example.com"}}
	byEmail := v1alpha1.User{Spec: v1alpha1.UserSpec{Username: "bob.jones@example.com"}}
	nameless := v1alpha1.User{}
	cases := []struct {
		name     string
		user     v1alpha1.User
		password string
		want     error
	}{
		{"twelve characters", alice, "abcdefghijkl", nil},
		{"eleven characters", alice, "abcdefghijk", ErrPasswordTooShort},
		{"eleven characters in many bytes", alice, strings.Repeat("ر", 11), ErrPasswordTooShort},
		{"twelve characters in many bytes", alice, strings.Repeat("ر", 12), nil},
		{"very long", alice, strings.Repeat("long ", 2000), nil},
		{"user name inside", alice, "my-ALICE-passphrase", ErrPasswordHasUsername},
		{"email local part inside", alice, "xx-a.smith-passphrase", ErrPasswordHasEmail},
		{"email domain is free", alice, "example.com is fine", nil},
		{"user name that is an address", byEmail, "BOB.JONES@example.com", ErrPasswordHasUsername},
		{"local part of an address user name", byEmail, "the bob.jones passphrase", ErrPasswordHasUsername},
		{"no user name and no email", nameless, "abcdefghijkl", nil},
	}
	for _, tc := range cases {
		if got := CheckPassword(tc.user, tc.password); !errors.Is(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
