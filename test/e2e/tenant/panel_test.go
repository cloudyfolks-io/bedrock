//go:build e2e

package tenant

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/gorilla/websocket"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	streamSubprotocol = "bedrock.stream.v1"
	settingName       = "loki.retention-days"
	eventTimeout      = 15 * time.Second
	settingsPath      = "/apis/platform.cloudyfolks.io/v1alpha1/settings"
)

type sessionAnswer struct {
	User struct {
		Name   string   `json:"name"`
		Groups []string `json:"groups"`
	} `json:"user"`
	Admin bool   `json:"admin"`
	CSRF  string `json:"csrf"`
	Host  string `json:"host"`
}

type authzAnswer struct {
	Results []struct {
		Allowed bool `json:"allowed"`
	} `json:"results"`
}

type streamFrame struct {
	Type            string `json:"type"`
	ID              string `json:"id"`
	Event           string `json:"event"`
	Code            string `json:"code"`
	ResourceVersion string `json:"resourceVersion"`
	Object          struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Spec struct {
			Value string `json:"value"`
		} `json:"spec"`
	} `json:"object"`
}

type subscribeFrame struct {
	Op              string `json:"op"`
	ID              string `json:"id"`
	Group           string `json:"group"`
	Version         string `json:"version"`
	Resource        string `json:"resource"`
	ResourceVersion string `json:"resourceVersion"`
}

// These fields are safe to retain. Keep raw HTTP and WebSocket data out of evidence.
type panelLoginEvidence struct {
	User        string    `json:"user"`
	Admin       bool      `json:"admin"`
	CSRFLength  int       `json:"csrf_length"`
	VMUID       types.UID `json:"vm_uid"`
	WithoutCSRF int       `json:"without_csrf"`
	WithCSRF    int       `json:"with_csrf"`
}

type panelStreamEvidence struct {
	Protocol      string `json:"protocol"`
	Event         string `json:"event"`
	Setting       string `json:"setting"`
	Value         string `json:"value"`
	Refusal       string `json:"refusal"`
	ForeignOrigin int    `json:"foreign_origin"`
}

func (c *loginClient) request(t *testing.T, e env, method, path, csrf, contentType, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, e.consoleURL(path), strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request %s: %v", path, err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	req.Header.Set("Origin", e.consoleURL(""))
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: read body: %v", method, path, err)
	}
	return resp.StatusCode, data
}

func decode[T any](t *testing.T, what string, data []byte) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("decode %s: %v: %s", what, err, printable(data))
	}
	return out
}

func requireSession(t *testing.T, e env, c *loginClient) sessionAnswer {
	t.Helper()
	status, body := c.request(t, e, http.MethodGet, "/proxy/v1/session", "", "", "")
	requireStatus(t, "session", status, http.StatusOK, body)
	session := decode[sessionAnswer](t, "session", body)
	if session.User.Name != "admin" || !session.Admin || len(session.CSRF) != 43 || session.Host != e.host {
		t.Fatalf("session of %q: admin %v, csrf length %d, host %q; want admin, true, 43 and %s", session.User.Name, session.Admin, len(session.CSRF), session.Host, e.host)
	}
	return session
}

func requireAuthz(t *testing.T, e env, c *loginClient, csrf string) {
	t.Helper()
	body := `{"checks":[{"verb":"delete","group":"platform.cloudyfolks.io","resource":"hosts"},{"verb":"get","resource":"nodes"}]}`
	status, data := c.request(t, e, http.MethodPost, "/proxy/v1/authz", csrf, "application/json", body)
	requireStatus(t, "authz", status, http.StatusOK, data)
	answer := decode[authzAnswer](t, "authz", data)
	if len(answer.Results) != 2 || !answer.Results[0].Allowed || !answer.Results[1].Allowed {
		t.Fatalf("authz answer %s, want both allowed for admin", printable(data))
	}
}

func requireInventory(t *testing.T, e env, c *loginClient, project, viewerToken string, expectedVMUID types.UID) types.UID {
	t.Helper()
	status, body := c.request(t, e, http.MethodGet, "/proxy/v1/projects", "", "", "")
	requireStatus(t, "admin project list", status, http.StatusOK, body)
	type projectRef struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	}
	projects := decode[struct {
		Projects []projectRef `json:"projects"`
	}](t, "project list", body)
	if !slices.ContainsFunc(projects.Projects, func(item projectRef) bool {
		return item.Name == project && item.Namespace == e.namespace
	}) {
		t.Fatalf("the admin project list omits %s in %s", project, e.namespace)
	}
	want, err := e.fetch(bedrockVirtualMachine, e.namespace, e.vm)
	if err != nil {
		t.Fatalf("read the expected inventory VM: %v", err)
	}
	if expectedVMUID != "" && want.GetUID() != expectedVMUID {
		t.Fatal("inventory fixture differs from the approved VM")
	}
	query := url.Values{"limit": {"50"}, "fieldSelector": {"metadata.name=" + e.vm}}
	clusterList := "/apis/" + computev1.GroupVersion.String() + "/virtualmachines?" + query.Encode()
	status, body = c.request(t, e, http.MethodGet, clusterList, "", "", "")
	requireStatus(t, "admin cluster VM list", status, http.StatusOK, body)
	list := decode[computev1.VirtualMachineList](t, "admin inventory", body)
	if !slices.ContainsFunc(list.Items, func(item computev1.VirtualMachine) bool {
		return item.UID == want.GetUID() && item.Name == want.GetName() && item.Namespace == want.GetNamespace()
	}) {
		t.Fatalf("the admin inventory omits VM %s/%s", e.namespace, e.vm)
	}
	status, body = e.bearer(t, viewerToken, http.MethodGet, e.apiURL(clusterList))
	requireStatus(t, "project viewer cluster VM list", status, http.StatusForbidden, body)
	projectList := "/apis/" + computev1.GroupVersion.String() + "/namespaces/" + e.namespace + "/virtualmachines?" + query.Encode()
	status, body = e.bearer(t, viewerToken, http.MethodGet, e.apiURL(projectList))
	requireStatus(t, "project viewer namespace VM list", status, http.StatusOK, body)
	list = decode[computev1.VirtualMachineList](t, "viewer inventory", body)
	if len(list.Items) != 1 || list.Items[0].UID != want.GetUID() {
		t.Fatalf("the project inventory does not match VM %s/%s", e.namespace, e.vm)
	}
	return list.Items[0].UID
}

func requireCSRFGuard(t *testing.T, e env, c *loginClient, csrf, value string) (int, int) {
	t.Helper()
	patch := `{"spec":{"value":"` + value + `"}}`
	status, body := c.request(t, e, http.MethodPatch, settingsPath+"/"+settingName, "", "application/merge-patch+json", patch)
	if status != http.StatusForbidden || !strings.Contains(string(body), `"csrf"`) {
		t.Fatalf("patch without csrf: status %d: %s, want 403 csrf", status, printable(body))
	}
	withCSRF, body := c.request(t, e, http.MethodPatch, settingsPath+"/"+settingName, csrf, "application/merge-patch+json", patch)
	requireStatus(t, "patch with csrf", withCSRF, http.StatusOK, body)
	return status, withCSRF
}

func (e env) settingValue(t *testing.T) string {
	t.Helper()
	obj, err := e.fetch(bedrockSetting, "", settingName)
	if err != nil {
		t.Fatalf("read setting %s: %v", settingName, err)
	}
	value, _, _ := unstructured.NestedString(obj.Object, "spec", "value")
	return value
}

func (e env) patchSetting(t *testing.T, value string) {
	t.Helper()
	obj := objectOf(bedrockSetting)
	obj.SetName(settingName)
	patch := []byte(`{"spec":{"value":"` + value + `"}}`)
	if err := e.k8s.Patch(context.Background(), obj, client.RawPatch(types.MergePatchType, patch)); err != nil {
		t.Fatalf("patch setting %s: %v", settingName, err)
	}
}

func (c *loginClient) dialStream(e env, origin string) (*websocket.Conn, *http.Response, error) {
	dialer := websocket.Dialer{
		HandshakeTimeout: requestTimeout,
		Subprotocols:     []string{streamSubprotocol},
		TLSClientConfig:  trustingTransport(e.roots).TLSClientConfig,
		Jar:              c.jar,
	}
	return dialer.Dial("wss://console."+e.host+"/proxy/v1/stream", http.Header{"Origin": {origin}})
}

func readFrame(t *testing.T, conn *websocket.Conn, deadline time.Time) streamFrame {
	t.Helper()
	if !time.Now().Before(deadline) {
		t.Fatal("deadline reached before reading the expected stream frame")
	}
	_ = conn.SetReadDeadline(deadline)
	_, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read stream frame: %v", err)
	}
	return decode[streamFrame](t, "stream frame", data)
}

func listResourceVersion(t *testing.T, e env, c *loginClient) string {
	t.Helper()
	status, body := c.request(t, e, http.MethodGet, settingsPath, "", "", "")
	requireStatus(t, "list settings", status, http.StatusOK, body)
	list := decode[struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
	}](t, "settings list", body)
	if list.Metadata.ResourceVersion == "" {
		t.Fatalf("settings list carries no resourceVersion: %s", printable(body))
	}
	return list.Metadata.ResourceVersion
}

func requireStreamEvent(t *testing.T, e env, c *loginClient, previous string, protected bool) panelStreamEvidence {
	t.Helper()
	conn, resp, err := c.dialStream(e, e.consoleURL(""))
	if err != nil {
		t.Fatalf("stream handshake: %v (status %d)", err, statusOf(resp))
	}
	defer conn.Close()
	protocol := conn.Subprotocol()
	if protected && protocol != streamSubprotocol {
		t.Fatal("stream did not negotiate the expected subprotocol")
	}
	if hello := readFrame(t, conn, time.Now().Add(eventTimeout)); hello.Type != "hello" {
		t.Fatalf("first stream frame is %q, want hello", hello.Type)
	}
	subscribe := subscribeFrame{Op: "subscribe", ID: "s1", Group: "platform.cloudyfolks.io", Version: "v1alpha1", Resource: "settings", ResourceVersion: listResourceVersion(t, e, c)}
	if err := conn.WriteJSON(subscribe); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if frame := readFrame(t, conn, time.Now().Add(eventTimeout)); frame.Type != "subscribed" || frame.ID != "s1" {
		t.Fatalf("answer to subscribe = %+v, want subscribed s1", frame)
	}
	next := "5"
	if previous == next {
		next = "6"
	}
	t.Cleanup(func() { e.patchSetting(t, previous) })
	e.patchSetting(t, next)
	deadline := time.Now().Add(eventTimeout)
	var event streamFrame
	for {
		frame := readFrame(t, conn, deadline)
		if frame.Type == "error" {
			t.Fatalf("settings stream returned an error: %+v", frame)
		}
		if frame.Type == "event" && frame.ID == "s1" && frame.Event == "MODIFIED" &&
			frame.Object.Metadata.Name == settingName && frame.Object.Spec.Value == next {
			event = frame
			break
		}
	}
	if err := conn.WriteJSON(subscribeFrame{Op: "subscribe", ID: "s2", Group: "", Version: "v1", Resource: "secrets", ResourceVersion: "1"}); err != nil {
		t.Fatalf("subscribe to secrets: %v", err)
	}
	deadline = time.Now().Add(eventTimeout)
	for {
		refused := readFrame(t, conn, deadline)
		if refused.ID == "s2" {
			if refused.Type != "error" || refused.Code != "resource_not_allowed" {
				t.Fatalf("answer to the secrets subscription = %+v, want error resource_not_allowed", refused)
			}
			return panelStreamEvidence{
				Protocol: protocol, Event: event.Event, Setting: event.Object.Metadata.Name,
				Value: event.Object.Spec.Value, Refusal: refused.Code,
			}
		}
	}
}

func requirePanelCluster(t *testing.T, e env, uid string) types.UID {
	t.Helper()
	cluster, err := e.fetch(corev1.SchemeGroupVersion.WithKind("Namespace"), "", "kube-system")
	if err != nil {
		t.Fatalf("read the panel cluster UID: %v", err)
	}
	if string(cluster.GetUID()) != uid {
		t.Fatal("panel cluster differs from the approved guest")
	}
	return cluster.GetUID()
}

func TestPanelLoginAndStream(t *testing.T) {
	e := setupEnv(t)
	proofFile := os.Getenv("E2E_PANEL_PROOF")
	var guestUID, vmUID types.UID
	if proofFile != "" {
		guestUID = requirePanelCluster(t, e, requireEnv(t, "E2E_PANEL_GUEST_UID"))
		vmUID = types.UID(requireEnv(t, "E2E_PANEL_VM_UID"))
	}
	adminToken := requireEnv(t, "TOKEN_ADMIN")
	c := newLoginClient(t, e)
	c.signInAsAdmin(t, e, requireEnv(t, "ADMIN_PASSWORD"))

	var session sessionAnswer
	var login panelLoginEvidence
	t.Run("the session names the admin", func(t *testing.T) {
		session = requireSession(t, e, c)
		login.User, login.Admin, login.CSRFLength = session.User.Name, session.Admin, len(session.CSRF)
	})

	t.Run("access checks answer for the admin", func(t *testing.T) {
		requireAuthz(t, e, c, session.CSRF)
	})

	t.Run("the admin lists resources and a project viewer stays in their project", func(t *testing.T) {
		login.VMUID = requireInventory(t, e, c, requireEnv(t, "PROJECT"), requireEnv(t, "TOKEN_VIEWER"), vmUID)
	})

	previous := e.settingValue(t)

	t.Run("writes need the csrf header", func(t *testing.T) {
		login.WithoutCSRF, login.WithCSRF = requireCSRFGuard(t, e, c, session.CSRF, previous)
	})

	var streaming panelStreamEvidence
	t.Run("the stream delivers a setting change", func(t *testing.T) {
		streaming = requireStreamEvent(t, e, c, previous, proofFile != "")
	})

	t.Run("the stream refuses a foreign origin", func(t *testing.T) {
		conn, resp, err := c.dialStream(e, "https://evil.test")
		if err == nil {
			conn.Close()
			t.Fatalf("stream accepted the origin https://evil.test")
		}
		if resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("foreign origin: %v, want status 403", err)
		}
		streaming.ForeignOrigin = resp.StatusCode
	})

	t.Run("the API host accepts the bearer and refuses junk", func(t *testing.T) {
		status, body := e.bearer(t, adminToken, http.MethodGet, e.apiURL("/apis/platform.cloudyfolks.io/v1alpha1/hosts"))
		requireStatus(t, "api with the admin token", status, http.StatusOK, body)
		status, body = e.bearer(t, "junk", http.MethodGet, e.apiURL("/apis/platform.cloudyfolks.io/v1alpha1/hosts"))
		requireStatus(t, "api with junk", status, http.StatusUnauthorized, body)
		status, body = e.bearer(t, adminToken, http.MethodGet, e.apiURL("/oauth/login"))
		requireStatus(t, "oauth login on the API host", status, http.StatusNotFound, body)
	})

	if proofFile != "" && !t.Failed() {
		requirePanelCluster(t, e, string(guestUID))
		evidence := struct {
			Test      string              `json:"test"`
			GuestUID  types.UID           `json:"guest_uid"`
			Login     panelLoginEvidence  `json:"panel_login"`
			Streaming panelStreamEvidence `json:"streaming"`
		}{Test: t.Name(), GuestUID: guestUID, Login: login, Streaming: streaming}
		raw, err := json.Marshal(evidence)
		if err != nil {
			t.Fatal("encode panel evidence")
		}
		if err := os.WriteFile(proofFile, raw, 0600); err != nil {
			t.Fatal("write panel evidence")
		}
	}
}
