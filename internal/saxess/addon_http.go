package saxess

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cloudyfolks-io/bedrock/internal/authn/factor"
)

const (
	maxFactorBody = 16 << 10
	enrolmentText = "In sAxess Pro, add an account with these values. An administrator then approves the device."
)

// NewFactorHandler serves the factor API of internal/authn/factor. Serve it
// behind FactorTLSConfig only: the handler trusts every caller. publicURL is
// where the phones reach the add-on.
func NewFactorHandler(b *Backend, publicURL string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /v1/challenges/{id}", func(w http.ResponseWriter, r *http.Request) {
		var request factor.ChallengeRequest
		if !readFactorJSON(w, r, &request) {
			return
		}
		expiresAt, err := b.StartFactorChallenge(r.Context(), r.PathValue("id"), request)
		if err != nil {
			writeFactorError(w, r, err)
			return
		}
		writeFactorJSON(w, http.StatusOK, factor.PendingChallenge{State: factor.StatePending, ExpiresAt: metav1.NewTime(expiresAt)})
	})
	mux.HandleFunc("GET /v1/challenges/{id}", func(w http.ResponseWriter, r *http.Request) {
		subject, state, err := b.FactorChallenge(r.Context(), r.PathValue("id"))
		if err != nil {
			writeFactorError(w, r, err)
			return
		}
		writeFactorJSON(w, http.StatusOK, factor.Status{Subject: subject, State: state})
	})
	mux.HandleFunc("POST /v1/subjects/{subject}/enrolments", func(w http.ResponseWriter, r *http.Request) {
		var request factor.EnrolmentRequest
		if !readFactorJSON(w, r, &request) {
			return
		}
		invite, err := b.Enrol(r.Context(), r.PathValue("subject"), request.Username, request.Email)
		if err != nil {
			writeFactorError(w, r, err)
			return
		}
		display, err := enrolmentDisplay(invite, publicURL)
		if err != nil {
			writeFactorError(w, r, err)
			return
		}
		writeFactorJSON(w, http.StatusOK, factor.Enrolment{ExpiresAt: metav1.NewTime(invite.ExpiresAt), Display: display})
	})
	mux.HandleFunc("GET /v1/subjects/{subject}", func(w http.ResponseWriter, r *http.Request) {
		subject := r.PathValue("subject")
		state, err := b.SubjectState(r.Context(), subject)
		if err != nil {
			writeFactorError(w, r, err)
			return
		}
		writeFactorJSON(w, http.StatusOK, factor.Status{Subject: subject, State: state})
	})
	mux.HandleFunc("DELETE /v1/subjects/{subject}", func(w http.ResponseWriter, r *http.Request) {
		if err := b.ForgetSubject(r.Context(), r.PathValue("subject")); err != nil {
			writeFactorError(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

// The QR code holds the invite in the form of `bedrock authn saxess invite`.
func enrolmentDisplay(invite EnrollmentInvite, publicURL string) (factor.Display, error) {
	encoded, err := json.Marshal(invite)
	if err != nil {
		return factor.Display{}, err
	}
	display := factor.Display{Text: enrolmentText, QR: string(encoded)}
	if publicURL != "" {
		display.Values = append(display.Values, factor.DisplayValue{Label: "Server", Value: publicURL})
	}
	display.Values = append(display.Values,
		factor.DisplayValue{Label: "Invite token", Value: invite.Token},
		factor.DisplayValue{Label: "Invite payload", Value: invite.Payload})
	return display, nil
}

// Unknown fields pass, because bedrock-authn is upgraded before the add-on.
func readFactorJSON(w http.ResponseWriter, r *http.Request, into any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxFactorBody))
	if err == nil {
		err = json.Unmarshal(body, into)
	}
	if err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return false
	}
	return true
}

func writeFactorJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// The log holds no path: it names the subject and the challenge.
func writeFactorError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrEmailRequired):
		writeFactorJSON(w, http.StatusUnprocessableEntity, factor.Problem{Error: factor.CodeEmailRequired})
	case errors.Is(err, ErrEmailTaken):
		writeFactorJSON(w, http.StatusUnprocessableEntity, factor.Problem{Error: factor.CodeEmailTaken})
	case errors.Is(err, ErrUnknownSubject), errors.Is(err, ErrUnknownChallenge):
		http.Error(w, "not found", http.StatusNotFound)
	case errors.Is(err, ErrChallengeConflict):
		http.Error(w, "conflict", http.StatusConflict)
	case errors.Is(err, ErrChallengeBusy):
		http.Error(w, "busy", http.StatusTooManyRequests)
	case errors.Is(err, ErrInvalidChallenge), errors.Is(err, ErrEnrollmentRejected):
		http.Error(w, "invalid request", http.StatusBadRequest)
	default:
		slog.ErrorContext(r.Context(), "factor request failed", "method", r.Method, "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
	}
}

// NewMobileHandler serves the four paths of the sAxess Pro app and nothing else.
func NewMobileHandler(b *Backend) http.Handler {
	mobile := NewMobileHTTP(b.Authenticate, b)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/employees/devices/register", NewRegistrationHTTP(b).RegisterDevice)
	mux.HandleFunc("/api/employees/get-details", b.GetDetails)
	mux.HandleFunc("/api/employees/get-requests", mobile.GetRequests)
	mux.HandleFunc("/api/auth/send_consent", mobile.SendConsent)
	return mux
}

// FactorTLSConfig accepts only a client certificate of the CA in caFile that
// has the DNS name clientName and the usage of a client. It reads the CA at
// each handshake, so a renewed one needs no restart.
func FactorTLSConfig(certificate func(*tls.ClientHelloInfo) (*tls.Certificate, error), caFile, clientName string) *tls.Config {
	verify := func(state tls.ConnectionState) error {
		leaf := state.PeerCertificates[0]
		if !slices.Contains(leaf.DNSNames, clientName) || !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageClientAuth) {
			return errors.New("the client certificate is not the one of bedrock-authn")
		}
		return nil
	}
	return &tls.Config{
		MinVersion:     tls.VersionTLS13,
		GetCertificate: certificate,
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			ca, err := os.ReadFile(caFile)
			if err != nil {
				return nil, err
			}
			clients := x509.NewCertPool()
			if !clients.AppendCertsFromPEM(ca) {
				return nil, errors.New("the client CA file holds no certificate")
			}
			return &tls.Config{
				MinVersion: tls.VersionTLS13, GetCertificate: certificate,
				ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clients, VerifyConnection: verify,
			}, nil
		},
	}
}
