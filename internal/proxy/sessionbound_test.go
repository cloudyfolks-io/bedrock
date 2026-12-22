package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

type endingSessions struct{ ended atomic.Bool }

func (s *endingSessions) Resolve(context.Context, string) (Principal, error) {
	if s.ended.Load() {
		return Principal{}, ErrSessionEnded
	}
	return Principal{Subject: "alice"}, nil
}

func TestARequestEndsWithItsSession(t *testing.T) {
	sessions := &endingSessions{}
	finished := make(chan error, 1)
	handler := whileSession(sessions, 5*time.Millisecond, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		sessions.ended.Store(true)
		select {
		case <-r.Context().Done():
			finished <- nil
		case <-time.After(5 * time.Second):
			finished <- context.DeadlineExceeded
		}
	}))
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.AddCookie(&http.Cookie{Name: CookieSession, Value: "cookie"})
	handler.ServeHTTP(httptest.NewRecorder(), request)
	if err := <-finished; err != nil {
		t.Fatal("a stream must end when the session ends")
	}
}
