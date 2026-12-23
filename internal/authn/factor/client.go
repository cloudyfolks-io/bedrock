package factor

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

// CertDir is where bedrock-authn mounts the Secret of its client certificate.
const CertDir = "/factor-client"

const (
	requestTimeout = 5 * time.Second
	maxResponse    = 16 << 10
)

var (
	// ErrUnavailable is every failure of the add-on. The reason goes to the log.
	ErrUnavailable = errors.New("factor provider unavailable")
	// ErrNotFound means that the add-on does not know the challenge or the
	// subject, or that the challenge expired.
	ErrNotFound = errors.New("unknown to the factor provider")
	// ErrBusy means that the subject has too many challenges at the add-on.
	ErrBusy          = errors.New("the factor provider is busy")
	ErrEmailRequired = errors.New("the factor provider requires an email address")
	ErrEmailTaken    = errors.New("the factor provider has the email address of another user")
)

// Client calls the add-on of one FactorProvider. It reads the certificate files
// at each handshake, so a renewed certificate needs no restart.
type Client struct {
	provider string
	server   string
	address  string
	certDir  string
	timeout  time.Duration
	dial     Dialer
}

// Dialer connects to the Service of an add-on.
type Dialer func(ctx context.Context, network, address string) (net.Conn, error)

// DialingWith returns a client that connects with dial, such as to a fake
// add-on. Nil keeps the client as it is.
func (c *Client) DialingWith(dial Dialer) *Client {
	if dial == nil {
		return c
	}
	next := *c
	next.dial = dial
	return &next
}

// New returns the client of a provider with the tls.crt, tls.key and ca.crt of
// certDir.
func New(provider iamv1.FactorProvider, certDir string) *Client {
	service := provider.Spec.Service
	server := service.Name + "." + service.Namespace + ".svc"
	return &Client{
		provider: provider.Name,
		server:   server,
		address:  fmt.Sprintf("%s:%d", server, service.Port),
		certDir:  certDir,
		timeout:  requestTimeout,
		dial:     (&net.Dialer{}).DialContext,
	}
}

// StartChallenge asks the add-on to confirm the challenge id and returns when
// the add-on drops it. The same id and request again get the same answer.
func (c *Client) StartChallenge(ctx context.Context, id string, request ChallengeRequest) (metav1.Time, error) {
	var out PendingChallenge
	status, _, err := c.exchange(ctx, http.MethodPut, challengePath(id), request, &out, http.StatusOK)
	if status == http.StatusTooManyRequests {
		return metav1.Time{}, ErrBusy
	}
	if err == nil && (out.State != StatePending || out.ExpiresAt.IsZero()) {
		err = errors.New("the answer is no pending challenge")
	}
	if err != nil {
		return metav1.Time{}, c.unavailable(ctx, "start challenge", err)
	}
	return out.ExpiresAt, nil
}

// Challenge returns pending, approved or denied. An add-on that answers for
// another subject is unavailable.
func (c *Client) Challenge(ctx context.Context, id, subject string) (string, error) {
	return c.state(ctx, "read challenge", challengePath(id), subject, StatePending, StateApproved, StateDenied)
}

// Subject returns pending or ready.
func (c *Client) Subject(ctx context.Context, subject string) (string, error) {
	return c.state(ctx, "read subject", subjectPath(subject), subject, StatePending, StateReady)
}

// Enrol starts the enrolment of a device for the subject.
func (c *Client) Enrol(ctx context.Context, subject string, request EnrolmentRequest) (Enrolment, error) {
	var out Enrolment
	status, body, err := c.exchange(ctx, http.MethodPost, subjectPath(subject)+"/enrolments", request, &out, http.StatusOK)
	if status == http.StatusUnprocessableEntity {
		var problem Problem
		if json.Unmarshal(body, &problem) == nil {
			switch problem.Error {
			case CodeEmailRequired:
				return Enrolment{}, ErrEmailRequired
			case CodeEmailTaken:
				return Enrolment{}, ErrEmailTaken
			}
		}
	}
	if err == nil && out.ExpiresAt.IsZero() {
		err = errors.New("the enrolment has no expiry")
	}
	if err == nil {
		err = out.Display.check()
	}
	if err != nil {
		return Enrolment{}, c.unavailable(ctx, "enrol", err)
	}
	return out, nil
}

// Delete makes the add-on forget the subject. It succeeds for an unknown one.
func (c *Client) Delete(ctx context.Context, subject string) error {
	if _, _, err := c.exchange(ctx, http.MethodDelete, subjectPath(subject), nil, nil, http.StatusNoContent); err != nil {
		return c.unavailable(ctx, "delete subject", err)
	}
	return nil
}

func challengePath(id string) string { return "/v1/challenges/" + url.PathEscape(id) }

func subjectPath(subject string) string { return "/v1/subjects/" + url.PathEscape(subject) }

func (c *Client) state(ctx context.Context, operation, path, subject string, states ...string) (string, error) {
	var out Status
	status, _, err := c.exchange(ctx, http.MethodGet, path, nil, &out, http.StatusOK)
	if status == http.StatusNotFound {
		return "", ErrNotFound
	}
	if err == nil && out.Subject != subject {
		err = errors.New("the answer is for another subject")
	}
	if err == nil && !slices.Contains(states, out.State) {
		err = errors.New("the answer has an unknown state")
	}
	if err != nil {
		return "", c.unavailable(ctx, operation, err)
	}
	return out.State, nil
}

// exchange sends in and decodes into out an answer with the status want. The
// status and body are of any answer that was read, also with an error. No error
// holds the path or the body, which name the subject and the challenge.
func (c *Client) exchange(ctx context.Context, method, path string, in, out any, want int) (int, []byte, error) {
	status, body, err := c.send(ctx, method, path, in)
	switch {
	case err != nil:
		return 0, nil, err
	case status != want:
		return status, body, fmt.Errorf("status %d", status)
	case out != nil && json.Unmarshal(body, out) != nil:
		return status, body, errors.New("the answer is not the expected JSON")
	}
	return status, body, nil
}

func (c *Client) send(ctx context.Context, method, path string, in any) (int, []byte, error) {
	var payload io.Reader
	if in != nil {
		encoded, err := json.Marshal(in)
		if err != nil {
			return 0, nil, err
		}
		payload = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, "https://"+c.address+path, payload)
	if err != nil {
		return 0, nil, errors.New("the request cannot be built")
	}
	if in != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{
		Timeout: c.timeout,
		// A connection for each request: each one reads the certificate files,
		// and a client that is dropped leaves nothing open.
		Transport:     &http.Transport{DialTLSContext: c.dialTLS, DisableKeepAlives: true, MaxResponseHeaderBytes: maxResponse},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, nil, reason(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxResponse+1))
	if err != nil {
		return 0, nil, reason(err)
	}
	if len(body) > maxResponse {
		return 0, nil, fmt.Errorf("the answer is over %d bytes", maxResponse)
	}
	return response.StatusCode, body, nil
}

// dialError marks an error that is from before the first byte of an answer.
type dialError struct{ error }

func (e dialError) Unwrap() error { return e.error }

// reason is what of an error of net/http can be logged. The errors about an
// answer quote it, at any length, so none of their text is kept.
func reason(err error) error {
	var dial dialError
	var network *net.OpError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.As(err, &dial):
		return dial.error
	case errors.As(err, &network):
		return network
	}
	return errors.New("the answer is no valid HTTP")
}

func (c *Client) dialTLS(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := c.connect(ctx, network, address)
	if err != nil {
		return nil, dialError{err}
	}
	return conn, nil
}

func (c *Client) connect(ctx context.Context, network, address string) (net.Conn, error) {
	// The transport does not cancel a dial with its request.
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	config, err := c.tlsConfig()
	if err != nil {
		return nil, err
	}
	raw, err := c.dial(ctx, network, address)
	if err != nil {
		return nil, err
	}
	conn := tls.Client(raw, config)
	if err := conn.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return nil, err
	}
	return conn, nil
}

func (c *Client) tlsConfig() (*tls.Config, error) {
	pair, err := tls.LoadX509KeyPair(filepath.Join(c.certDir, "tls.crt"), filepath.Join(c.certDir, "tls.key"))
	if err != nil {
		return nil, fmt.Errorf("client certificate: %w", err)
	}
	ca, err := os.ReadFile(filepath.Join(c.certDir, "ca.crt"))
	if err != nil {
		return nil, fmt.Errorf("CA of the add-on: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("CA of the add-on: ca.crt holds no certificate")
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, ServerName: c.server, RootCAs: roots, Certificates: []tls.Certificate{pair}}, nil
}

func (c *Client) unavailable(ctx context.Context, operation string, err error) error {
	slog.WarnContext(ctx, "factor provider unavailable", "provider", c.provider, "operation", operation, "error", err)
	return ErrUnavailable
}
