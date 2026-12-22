package methods

import (
	"strings"
	"unicode/utf8"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

const minPasswordLength = 12

// PasswordError says why a password is refused. Code is the error code of the
// account API.
type PasswordError struct {
	Code    string
	message string
}

func (e *PasswordError) Error() string { return e.message }

var (
	ErrPasswordTooShort    = &PasswordError{Code: "password_too_short", message: "the password needs at least 12 characters"}
	ErrPasswordHasUsername = &PasswordError{Code: "password_has_username", message: "the password must not contain the user name"}
	ErrPasswordHasEmail    = &PasswordError{Code: "password_has_email", message: "the password must not contain the part of the email address before the @"}
)

// CheckPassword has no upper limit: argon2id reads the whole password.
func CheckPassword(user iamv1.User, password string) error {
	if utf8.RuneCountInString(password) < minPasswordLength {
		return ErrPasswordTooShort
	}
	lowered := strings.ToLower(password)
	holds := func(part string) bool { return part != "" && strings.Contains(lowered, strings.ToLower(part)) }
	if holds(user.Spec.Username) || holds(addressName(user.Spec.Username)) {
		return ErrPasswordHasUsername
	}
	if holds(addressName(user.Spec.Email)) {
		return ErrPasswordHasEmail
	}
	return nil
}

func addressName(address string) string {
	name, _, found := strings.Cut(address, "@")
	if !found {
		return ""
	}
	return name
}
