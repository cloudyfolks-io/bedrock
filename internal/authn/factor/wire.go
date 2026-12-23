// Package factor speaks to the add-on of a FactorProvider: the messages of the
// factor API under /v1 and the mutual TLS client of bedrock-authn. Changes to
// the messages only add fields, because authn is upgraded before the add-on.
package factor

import (
	"errors"
	"unicode/utf8"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The states of a challenge and of a subject.
const (
	StatePending  = "pending"
	StateApproved = "approved"
	StateDenied   = "denied"
	StateReady    = "ready"
)

// The errors of an enrolment that the user can act on.
const (
	CodeEmailRequired = "email_required"
	CodeEmailTaken    = "email_taken"
)

// ChallengeRequest is the body of PUT /v1/challenges/{id}. Subject is the UID
// of the Credential, never of the user.
type ChallengeRequest struct {
	Subject   string      `json:"subject"`
	Use       string      `json:"use"`
	Code      string      `json:"code"`
	ExpiresAt metav1.Time `json:"expiresAt"`
}

// PendingChallenge answers a ChallengeRequest.
type PendingChallenge struct {
	State     string      `json:"state"`
	ExpiresAt metav1.Time `json:"expiresAt"`
}

// Status answers GET /v1/challenges/{id} and GET /v1/subjects/{subject}.
type Status struct {
	Subject string `json:"subject"`
	State   string `json:"state"`
}

// EnrolmentRequest is the body of POST /v1/subjects/{subject}/enrolments.
type EnrolmentRequest struct {
	Username string `json:"username"`
	Email    string `json:"email"`
}

// Enrolment answers an EnrolmentRequest.
type Enrolment struct {
	ExpiresAt metav1.Time `json:"expiresAt"`
	Display   Display     `json:"display"`
}

// Display is what the account page shows of an add-on, as text only.
type Display struct {
	Text   string         `json:"text,omitempty"`
	Values []DisplayValue `json:"values,omitempty"`
	QR     string         `json:"qr,omitempty"`
}

// DisplayValue is a value that the user can copy.
type DisplayValue struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// Problem is the body of a refused enrolment.
type Problem struct {
	Error string `json:"error"`
}

func (d Display) check() error {
	long := func(text string, limit int) bool { return utf8.RuneCountInString(text) > limit }
	tooMuch := long(d.Text, 200) || long(d.QR, 1024) || len(d.Values) > 4
	for _, value := range d.Values {
		tooMuch = tooMuch || long(value.Label, 32) || long(value.Value, 128)
	}
	if tooMuch {
		return errors.New("the display is over its limits")
	}
	return nil
}
