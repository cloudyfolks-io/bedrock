package testenv

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
)

var errTestEnded = errors.New("the test that owned this connection has ended")

// gate cuts the clients of a test off when the test ends, so that a controller that is
// still shutting down can neither read nor change what the next test works with.
type gate struct {
	mu     sync.Mutex
	closed bool
	active int
	quiet  chan struct{}
	ended  context.Context
	end    context.CancelFunc
	seen   traces
}

// traces are the effects of a test that a comparison of etcd misses when the test cleans up after itself.
type traces struct {
	access, policies bool
	// lasting names a change that the API server does not forget in a way that can be waited for.
	lasting string
}

func newGate() *gate {
	ended, end := context.WithCancel(context.Background())
	return &gate{quiet: make(chan struct{}), ended: ended, end: end}
}

func (g *gate) wrap(next http.RoundTripper) http.RoundTripper {
	return gatedTransport{gate: g, next: next}
}

// close waits for the requests that are being served, because their writes can still be stored.
func (g *gate) close() error {
	g.mu.Lock()
	g.closed = true
	if g.active == 0 {
		close(g.quiet)
	}
	g.mu.Unlock()
	g.end()
	select {
	case <-g.quiet:
		return nil
	case <-time.After(15 * time.Second):
		return errors.New("a request of the test did not finish")
	}
}

func (g *gate) enter() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.active++
	return true
}

func (g *gate) leave() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.active--
	if g.closed && g.active == 0 {
		close(g.quiet)
	}
}

type gatedTransport struct {
	gate *gate
	next http.RoundTripper
}

func (t gatedTransport) WrappedRoundTripper() http.RoundTripper { return t.next }

func (t gatedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !t.gate.enter() {
		return nil, errTestEnded
	}
	defer t.gate.leave()
	if longRunning(req) {
		ctx, cancel := context.WithCancel(req.Context())
		context.AfterFunc(t.gate.ended, cancel)
		return t.next.RoundTrip(req.WithContext(ctx))
	}
	if req.Method == http.MethodGet || req.Method == http.MethodHead {
		return t.next.RoundTrip(req)
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	// The API server can store a write whose caller has given up. Wait for its answer, so that close does too.
	// A caller with a short deadline therefore waits as long as the API server stays silent.
	resp, err := t.next.RoundTrip(req.WithContext(context.WithoutCancel(req.Context())))
	t.gate.note(req, resp)
	if gaveUp := req.Context().Err(); gaveUp != nil && err == nil {
		_ = resp.Body.Close()
		return nil, gaveUp
	}
	return resp, err
}

func (g *gate) note(req *http.Request, resp *http.Response) {
	// A write can be stored even if the answer is a server error, such as a timeout.
	refused := resp != nil && resp.StatusCode >= http.StatusMultipleChoices && resp.StatusCode < http.StatusInternalServerError
	if refused || req.URL.Query().Has("dryRun") {
		return
	}
	group, resource := target(req.URL.Path)
	removed := req.Method == http.MethodDelete
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case group == "rbac.authorization.k8s.io":
		g.seen.access = true
	case group == "admissionregistration.k8s.io" && resource == "validatingadmissionpolicybindings",
		group == "admissionregistration.k8s.io" && resource == "validatingadmissionpolicies" && !removed:
		g.seen.policies = true
	case group == "admissionregistration.k8s.io", group == "flowcontrol.apiserver.k8s.io", group == "apiregistration.k8s.io",
		group == "apiextensions.k8s.io" && removed:
		g.seen.lasting = req.Method + " " + req.URL.Path
	}
}

// target returns the API group and the resource of a request.
func target(path string) (group, resource string) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) < 4 || parts[0] != "apis" {
		return "", ""
	}
	group, parts = parts[1], parts[3:]
	if len(parts) > 2 && parts[0] == "namespaces" {
		parts = parts[2:]
	}
	return group, parts[0]
}

func longRunning(req *http.Request) bool {
	query := req.URL.Query()
	return query.Get("watch") == "true" || query.Get("watch") == "1" || query.Get("follow") == "true" || req.Header.Get("Upgrade") != ""
}
