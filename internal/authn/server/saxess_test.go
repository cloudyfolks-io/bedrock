package server

import (
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The paths of the sAxess Pro app belong to the add-on.
func TestTheSignInServerHasNoMobilePaths(t *testing.T) {
	c, cfg := startTestEnv(t)
	seedCluster(t, c)
	saveSigningKey(t, c, time.Now().Add(-time.Minute))
	handler, err := New(t.Context(), Config{RestConfig: cfg, Random: rand.Reader, Clock: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	for _, path := range []string{"/api/employees/devices/register", "/api/employees/get-details", "/api/employees/get-requests", "/api/auth/send_consent"} {
		res := request(t, server.Client(), server, http.MethodPost, "sso."+testHost, path, nil, nil)
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("%s: got %d, want 404", path, res.StatusCode)
		}
	}
}
