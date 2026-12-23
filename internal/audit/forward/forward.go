// Package forward sends the audit log of a controller to an outside receiver.
// Delivery is at least once: the position moves only after the receiver took
// the events. The log files stay the record.
package forward

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// What the DaemonSet and the command agree on.
const (
	URLEnv      = "BEDROCK_AUDIT_EXPORT_URL"
	CAEnv       = "BEDROCK_AUDIT_EXPORT_CA"
	ObjectsEnv  = "BEDROCK_AUDIT_EXPORT_OBJECTS"
	SecretName  = "bedrock-audit-export"
	TokenKey    = "token"
	TokenDir    = "/var/run/secrets/bedrock-audit-export"
	StateFile   = "position.json"
	MetricsPort = 8080
)

type Config struct {
	// Dir holds the audit log of the API server.
	Dir string
	// StateFile keeps the position between two starts.
	StateFile string
	URL       string
	// CA is a PEM bundle that is trusted besides the system roots.
	CA []byte
	// Objects sends requestObject and responseObject too. They can hold
	// secrets of users, such as the user data of a virtual machine.
	Objects bool
	// TokenFile is sent as bearer token when it exists.
	TokenFile string
}

var (
	errTooLarge = errors.New("the receiver refuses a body of this size")
	errSmaller  = errors.New("the next batch is smaller")
)

type state struct {
	position
	LostAt int64 `json:"lostAt,omitempty"`
}

type Forwarder struct {
	config                       Config
	client                       *http.Client
	state                        state
	poll, minBackoff, maxBackoff time.Duration
	maxEvents, maxBytes          int
	// limit is below maxEvents while the receiver does not take full batches.
	limit                                       int
	registry                                    *prometheus.Registry
	pending, lastSuccess, lastLoss              prometheus.Gauge
	events, failures, skipped, batches, trimmed prometheus.Counter
}

func New(config Config) (*Forwarder, error) {
	target, err := url.Parse(config.URL)
	if err != nil || target.Scheme != "https" {
		return nil, errors.New("the receiver needs an https URL")
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		return nil, err
	}
	roots.AppendCertsFromPEM(config.CA)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	f := &Forwarder{
		config: config,
		client: &http.Client{
			Transport: transport,
			Timeout:   30 * time.Second,
			// A redirect can turn the POST into a GET, whose 200 is no delivery.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		poll: 2 * time.Second, minBackoff: time.Second, maxBackoff: time.Minute,
		maxEvents: 1000, maxBytes: 4 << 20,
		registry:    prometheus.NewRegistry(),
		pending:     gauge("pending_bytes", "Bytes of the audit log that the receiver has not taken."),
		lastSuccess: gauge("last_success_timestamp_seconds", "Time of the last batch that the receiver took, or of the start of the pod."),
		lastLoss:    gauge("last_loss_timestamp_seconds", "Time when a log file rotated away before it was sent."),
		events:      counter("events_total", "Events that the receiver took."),
		batches:     counter("batches_total", "Batches that the receiver took."),
		failures:    counter("failures_total", "Attempts that sent nothing."),
		skipped:     counter("skipped_lines_total", "Lines of the log that are no event."),
		trimmed:     counter("trimmed_events_total", "Events that were sent without requestObject and responseObject."),
	}
	f.registry.MustRegister(f.pending, f.lastSuccess, f.lastLoss, f.events, f.batches, f.failures, f.skipped, f.trimmed)
	raw, err := os.ReadFile(config.StateFile)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	// A state file that a crash cut short starts again at the oldest file.
	if err == nil && json.Unmarshal(raw, &f.state) != nil {
		f.state = state{}
	}
	f.lastLoss.Set(float64(f.state.LostAt))
	// At 0 the receiver would look stalled for decades right after a start.
	f.lastSuccess.SetToCurrentTime()
	return f, nil
}

func gauge(name, help string) prometheus.Gauge {
	return prometheus.NewGauge(prometheus.GaugeOpts{Name: "bedrock_audit_forward_" + name, Help: help})
}

func counter(name, help string) prometheus.Counter {
	return prometheus.NewCounter(prometheus.CounterOpts{Name: "bedrock_audit_forward_" + name, Help: help})
}

func (f *Forwarder) Gatherer() prometheus.Gatherer {
	return f.registry
}

// Run sends until the context ends.
func (f *Forwarder) Run(ctx context.Context) {
	backoff := f.minBackoff
	for ctx.Err() == nil {
		moved, err := f.step(ctx)
		wait := f.poll
		switch {
		case errors.Is(err, errSmaller):
			f.failures.Inc()
			slog.Warn("forward the audit log", "error", err)
			wait = 0
		case err != nil:
			f.failures.Inc()
			slog.Warn("forward the audit log", "error", err, "retry", backoff)
			wait, backoff = backoff, min(2*backoff, f.maxBackoff)
		case moved:
			wait, backoff = 0, f.minBackoff
		default:
			backoff = f.minBackoff
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

// step sends the next batch. moved says that the position changed.
func (f *Forwarder) step(ctx context.Context) (moved bool, err error) {
	files, err := scan(f.config.Dir)
	if err != nil {
		return false, err
	}
	if _, _, lost := locate(files, f.state.position); lost {
		slog.Error("audit log files rotated away before they were sent")
		now := time.Now().Unix()
		f.lastLoss.Set(float64(now))
		if err := f.save(state{position: position{File: files[0].id}, LostAt: now}); err != nil {
			return false, err
		}
	}
	// Without a position, a file that rotates away before the first delivery
	// would not count as lost.
	if f.state.File == "" && len(files) > 0 {
		if err := f.save(state{position: position{File: files[0].id}, LostAt: f.state.LostAt}); err != nil {
			return false, err
		}
	}
	f.pending.Set(float64(pendingBytes(files, f.state.position)))
	maxEvents := f.maxEvents
	if f.limit > 0 {
		maxEvents = min(f.limit, f.maxEvents)
	}
	next, err := read(files, f.state.position, maxEvents, f.maxBytes)
	if err != nil {
		return false, err
	}
	if next.next == f.state.position {
		return false, nil
	}
	if len(next.events) > 0 {
		if err := f.deliver(ctx, f.allowed(next.events)); err != nil {
			return false, err
		}
		f.events.Add(float64(len(next.events)))
		f.batches.Inc()
		f.lastSuccess.SetToCurrentTime()
	}
	f.skipped.Add(float64(next.skipped))
	f.pending.Set(float64(pendingBytes(files, next.next)))
	return true, f.save(state{position: next.next, LostAt: f.state.LostAt})
}

// deliver sends one batch. A batch that is too large for the receiver or for
// the link gets smaller, and a single event that is too large loses its bodies.
// The log file on the host keeps them.
func (f *Forwarder) deliver(ctx context.Context, events []json.RawMessage) error {
	err := f.send(ctx, events)
	if errors.Is(err, errTooLarge) && len(events) == 1 {
		if short, ok := withoutObjects(events[0]); ok {
			if err = f.send(ctx, []json.RawMessage{short}); err == nil {
				f.trimmed.Inc()
				slog.Warn("sent an audit event without its objects, the receiver refuses its size", "bytes", len(events[0]))
			}
		}
	}
	var network net.Error
	switch {
	case err == nil:
		// Doubling finds the full size again without a jump back to it.
		if f.limit *= 2; f.limit >= f.maxEvents {
			f.limit = 0
		}
	case len(events) == 1:
	case errors.Is(err, errTooLarge):
		f.limit = len(events) / 2
		return fmt.Errorf("%w: %w", errSmaller, err)
	case errors.As(err, &network) && network.Timeout():
		f.limit = len(events) / 2
	}
	return err
}

// allowed is what may leave the cluster.
func (f *Forwarder) allowed(events []json.RawMessage) []json.RawMessage {
	if f.config.Objects {
		return events
	}
	out := make([]json.RawMessage, len(events))
	for i, event := range events {
		out[i] = event
		if short, ok := withoutObjects(event); ok {
			out[i] = short
		}
	}
	return out
}

func withoutObjects(event json.RawMessage) (json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(event, &fields) != nil || fields["requestObject"] == nil && fields["responseObject"] == nil {
		return nil, false
	}
	delete(fields, "requestObject")
	delete(fields, "responseObject")
	short, err := json.Marshal(fields)
	return short, err == nil
}

// eventList joins the lines as they are. json.Marshal would escape <, > and &,
// and the body would grow far beyond the size of the batch.
func eventList(events []json.RawMessage) []byte {
	body := []byte(`{"apiVersion":"audit.k8s.io/v1","kind":"EventList","items":[`)
	for i, event := range events {
		if i > 0 {
			body = append(body, ',')
		}
		body = append(body, event...)
	}
	return append(body, "]}"...)
}

func (f *Forwarder) send(ctx context.Context, events []json.RawMessage) error {
	body := eventList(events)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, f.config.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	token, err := os.ReadFile(f.config.TokenFile)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read the token: %w", err)
	}
	if value := strings.TrimSpace(string(token)); value != "" {
		request.Header.Set("Authorization", "Bearer "+value)
	}
	response, err := f.client.Do(request)
	// The URL can carry a key in its query, and errors go to the log.
	var failed *url.Error
	if errors.As(err, &failed) {
		return fmt.Errorf("post to the receiver: %w", failed.Err)
	}
	if err != nil {
		return err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
	if response.StatusCode == http.StatusRequestEntityTooLarge {
		return fmt.Errorf("%w: %s", errTooLarge, response.Status)
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return fmt.Errorf("the receiver answers %s", response.Status)
	}
	return nil
}

// save keeps the position in memory also when the disk refuses it, so that a
// running forwarder does not send the same events again and again.
func (f *Forwarder) save(next state) error {
	f.state = next
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	temporary := filepath.Join(filepath.Dir(f.config.StateFile), "."+filepath.Base(f.config.StateFile))
	if err := os.WriteFile(temporary, raw, 0o600); err != nil {
		return fmt.Errorf("save the position: %w", err)
	}
	return os.Rename(temporary, f.config.StateFile)
}
