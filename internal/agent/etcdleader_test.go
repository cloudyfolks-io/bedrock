package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func etcdLeaderServer(t *testing.T, leader string, moved *string) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case etcdStatusPath:
			_, _ = io.WriteString(w, `{"header":{"member_id":"11"},"leader":"`+leader+`"}`)
		case etcdMemberListPath:
			_, _ = io.WriteString(w, `{"members":[{"ID":"11","clientURLs":["`+srv.URL+`"]},{"ID":"22","clientURLs":["`+srv.URL+`"],"isLearner":true},{"ID":"33","clientURLs":["`+srv.URL+`"]}]}`)
		case etcdHealthPath:
			_, _ = io.WriteString(w, `{"health":"true"}`)
		case etcdTransferLeadershipPath:
			body, _ := io.ReadAll(r.Body)
			*moved = string(body)
			_, _ = io.WriteString(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// S1-C: the restart of a leading member cost an election; the kube-vip
// holder on another controller lost its lease and the API VIP for 18.8 s.
func TestMoveEtcdLeaderOffHandsTheLeadershipToAVoter(t *testing.T) {
	var moved string
	srv := etcdLeaderServer(t, "11", &moved)
	to, err := moveEtcdLeaderOff(context.Background(), srv.Client(), srv.URL)
	if err != nil || to != "33" || !strings.Contains(moved, `"targetID":"33"`) {
		t.Fatalf("moved to %q (%s), %v", to, moved, err)
	}
}

func TestMoveEtcdLeaderOffLeavesAFollowerAlone(t *testing.T) {
	var moved string
	srv := etcdLeaderServer(t, "33", &moved)
	to, err := moveEtcdLeaderOff(context.Background(), srv.Client(), srv.URL)
	if err != nil || to != "" || moved != "" {
		t.Fatalf("moved to %q (%s), %v", to, moved, err)
	}
}
