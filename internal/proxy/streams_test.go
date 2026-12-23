package proxy

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	authorizationv1 "k8s.io/api/authorization/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	podExecPath = "/api/v1/namespaces/web/pods/p1/exec?command=sh"
	consolePath = "/apis/compute.cloudyfolks.io/v1alpha1/namespaces/web/virtualmachines/vm1/console/vnc"
	execPath    = "/apis/compute.cloudyfolks.io/v1alpha1/namespaces/web/containers/c1/exec"
)

var streamToken = "brk_" + strings.Repeat("a", 40)

// streamAPI is an API server whose streams never end by themselves, with what
// the proxy reads to review them.
type streamAPI struct {
	*fakeAPI
	rights  client.WithWatch
	reviews chan authorizationv1.SubjectAccessReviewSpec
	closed  chan struct{}
}

func (a *streamAPI) revoke(t *testing.T) {
	t.Helper()
	if err := a.rights.Delete(context.Background(), apiToken(streamToken, "alice")); err != nil {
		t.Fatal(err)
	}
}

func newStreamAPI(t *testing.T) *streamAPI {
	t.Helper()
	api := &streamAPI{reviews: make(chan authorizationv1.SubjectAccessReviewSpec, 1024), closed: make(chan struct{}, 8)}
	api.rights = openRights(t, func(review authorizationv1.SubjectAccessReviewSpec) {
		select {
		case api.reviews <- review:
		default:
		}
	}, apiToken(streamToken, "alice"), userNamed("alice"))
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	api.fakeAPI = newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/selfsubjectaccessreviews"):
			_, _ = w.Write([]byte(`{"apiVersion":"authorization.k8s.io/v1","kind":"SelfSubjectAccessReview","status":{"allowed":true}}`))
		case strings.HasSuffix(r.URL.Path, "/selfsubjectreviews"):
			_, _ = w.Write([]byte(`{"apiVersion":"authentication.k8s.io/v1","kind":"SelfSubjectReview","status":{"userInfo":{"username":"bedrock:alice"}}}`))
		case websocket.IsWebSocketUpgrade(r):
			ws, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer ws.Close()
			for {
				kind, data, err := ws.ReadMessage()
				if err != nil {
					api.closed <- struct{}{}
					return
				}
				_ = ws.WriteMessage(kind, data)
			}
		case r.Header.Get("Upgrade") != "":
			conn, buffered, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = buffered.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: " + r.Header.Get("Upgrade") + "\r\nConnection: Upgrade\r\n\r\n")
			_ = buffered.Flush()
			_, _ = io.Copy(conn, buffered)
			api.closed <- struct{}{}
		case r.URL.Query().Get("follow") == "true":
			_, _ = w.Write([]byte("line\n"))
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
			api.closed <- struct{}{}
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	})
	return api
}

// consoleHandler proxies an upgrade to the API server, as the consoles and the
// exec of Bedrock kinds do.
func consoleHandler(t *testing.T, api *streamAPI) SubresourceHandler {
	t.Helper()
	target, err := url.Parse(api.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := api.server.Client().Transport
	return func(_ context.Context, _ client.Client, _ client.ObjectKey, w http.ResponseWriter, r *http.Request) {
		proxy := &httputil.ReverseProxy{Transport: transport, Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Header.Del("Authorization")
		}}
		proxy.ServeHTTP(w, r)
	}
}

func streamServer(t *testing.T, api *streamAPI) *httptest.Server {
	t.Helper()
	upstream := api.upstream(t)
	subs := NewSubresources()
	upgraded := func(ctx context.Context, _ client.Client, _ client.ObjectKey, w http.ResponseWriter, r *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		stop := context.AfterFunc(ctx, func() { _ = ws.Close() })
		defer stop()
		for {
			kind, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			_ = ws.WriteMessage(kind, data)
		}
	}
	for _, err := range []error{
		subs.Register("virtualmachines", "console/vnc", consoleHandler(t, api)),
		subs.Register("containers", "exec", upgraded),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	router := SubresourceRouter(subs, upstream, fakeReader(t), api.rights, APIPassThrough(upstream))
	server := httptest.NewServer(requestLog(asCaller(router, streamToken)))
	t.Cleanup(server.Close)
	return server
}

func wsURL(server *httptest.Server, path string) string {
	return "ws" + strings.TrimPrefix(server.URL, "http") + path
}

func TestARevokedTokenClosesAWebSocketWithItsReason(t *testing.T) {
	checkAccessEvery(t, 50*time.Millisecond)
	for name, path := range map[string]string{
		"exec of a Pod":               podExecPath,
		"a console of a VM":           consolePath,
		"an upgrade by the handler":   execPath,
		"a port forward of a Service": "/api/v1/namespaces/web/services/s1/proxy/socket",
	} {
		t.Run(name, func(t *testing.T) {
			api := newStreamAPI(t)
			ws, _, err := websocket.DefaultDialer.Dial(wsURL(streamServer(t, api), path), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer ws.Close()
			_ = ws.SetReadDeadline(time.Now().Add(30 * time.Second))
			time.Sleep(300 * time.Millisecond)
			if err := ws.WriteMessage(websocket.BinaryMessage, []byte("ls")); err != nil {
				t.Fatal(err)
			}
			if _, data, err := ws.ReadMessage(); err != nil || string(data) != "ls" {
				t.Fatalf("the stream of a user with the right: %q %v", data, err)
			}
			api.revoke(t)
			_, _, err = ws.ReadMessage()
			var closed *websocket.CloseError
			if !errors.As(err, &closed) || closed.Code != 4403 || closed.Text != "access ended" {
				t.Fatalf("close = %v, want 4403 access ended", err)
			}
		})
	}
}

func TestARevokedTokenEndsAStreamOfAnotherProtocol(t *testing.T) {
	checkAccessEvery(t, 50*time.Millisecond)
	api := newStreamAPI(t)
	server := streamServer(t, api)
	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	_, _ = io.WriteString(conn, "POST "+podExecPath+" HTTP/1.1\r\nHost: x\r\nUpgrade: SPDY/3.1\r\nConnection: Upgrade\r\n\r\n")
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, nil)
	if err != nil || response.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("open: %v %v", response, err)
	}
	api.revoke(t)
	if _, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("the stream did not end: %v", err)
	}
}

func TestARevokedTokenEndsAFollowedLog(t *testing.T) {
	checkAccessEvery(t, 50*time.Millisecond)
	api := newStreamAPI(t)
	response, err := (&http.Client{Timeout: 30 * time.Second}).Get(streamServer(t, api).URL + "/api/v1/namespaces/web/pods/p1/log?follow=true")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	if line, err := reader.ReadString('\n'); err != nil || line != "line\n" {
		t.Fatalf("log: %q %v", line, err)
	}
	api.revoke(t)
	// The response breaks off or ends, as the upstream stream closes first.
	if _, err := reader.ReadString('\n'); !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		t.Fatalf("the log did not end: %v", err)
	}
}

// The API server checks exec, attach and port-forward over a WebSocket, which
// is a GET, for create too. An impersonating caller is checked as its target.
func TestTheReviewOfAPodStreamAsksWhatTheAPIServerAsked(t *testing.T) {
	checkAccessEvery(t, 20*time.Millisecond)
	api := newStreamAPI(t)
	header := http.Header{"Impersonate-User": {"bob"}}
	ws, _, err := websocket.DefaultDialer.Dial(wsURL(streamServer(t, api), podExecPath), header)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	exec := authorizationv1.ResourceAttributes{Namespace: "web", Verb: "get", Version: "v1", Resource: "pods", Subresource: "exec", Name: "p1"}
	create := exec
	create.Verb = "create"
	for _, want := range []struct {
		user       string
		attributes authorizationv1.ResourceAttributes
	}{
		{"bedrock:alice", authorizationv1.ResourceAttributes{Verb: "impersonate", Resource: "users", Name: "bob"}},
		{"bob", exec},
		{"bob", create},
	} {
		select {
		case review := <-api.reviews:
			if review.User != want.user || *review.ResourceAttributes != want.attributes {
				t.Fatalf("review = %s %+v, want %s %+v", review.User, *review.ResourceAttributes, want.user, want.attributes)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("no review %+v", want)
		}
	}
}

// Thousands of watches can be open, so none is reviewed. A watch ends soon
// instead, and the API server authorizes the next one.
func TestAWatchThroughTheProxyIsShortAndNeverReviewed(t *testing.T) {
	checkAccessEvery(t, 10*time.Millisecond)
	api := newStreamAPI(t)
	server := streamServer(t, api)
	limit := int(defaultWatchTimeout.Seconds())
	for query, want := range map[string]int{
		"watch=true":                       limit,
		"watch=1&timeoutSeconds=86400":     limit,
		"watch=true&timeoutSeconds=30":     30,
		"watch=true&timeoutSeconds=-1":     limit,
		"watch=true&timeoutSeconds=banana": limit,
	} {
		before := len(api.seen())
		response, err := http.Get(server.URL + "/api/v1/namespaces/web/pods?" + query)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		seen := api.seen()[before:]
		if len(seen) != 1 {
			t.Fatalf("%s: %d requests upstream, want 1", query, len(seen))
		}
		sent, err := url.ParseRequestURI(seen[0].URI)
		if err != nil {
			t.Fatal(err)
		}
		if got := sent.Query().Get("timeoutSeconds"); got != strconv.Itoa(want) {
			t.Errorf("%s: timeoutSeconds = %q, want %d", query, got, want)
		}
	}
}
