package testenv

import (
	"context"
	"errors"
	"net/http"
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
}

func newGate() *gate {
	ended, end := context.WithCancel(context.Background())
	return &gate{quiet: make(chan struct{}), ended: ended, end: end}
}

func (g *gate) wrap(next http.RoundTripper) http.RoundTripper {
	return gatedTransport{gate: g, next: next}
}

// close waits for the requests that are being served, because a cancelled write can still be stored.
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
		req = req.WithContext(ctx)
	}
	return t.next.RoundTrip(req)
}

func longRunning(req *http.Request) bool {
	query := req.URL.Query()
	return query.Get("watch") == "true" || query.Get("watch") == "1" || query.Get("follow") == "true" || req.Header.Get("Upgrade") != ""
}
