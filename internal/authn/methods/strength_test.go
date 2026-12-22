package methods

import (
	"errors"
	"strings"
	"testing"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

func TestCheckPassword(t *testing.T) {
	alice := iamv1.User{Spec: iamv1.UserSpec{Username: "alice", Email: "A.Smith@example.com"}}
	byEmail := iamv1.User{Spec: iamv1.UserSpec{Username: "bob.jones@example.com"}}
	nameless := iamv1.User{}
	cases := []struct {
		name     string
		user     iamv1.User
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
