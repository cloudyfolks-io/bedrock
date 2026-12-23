package compute

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/audit"
	"github.com/cloudyfolks-io/bedrock/internal/proxy"
	"github.com/cloudyfolks-io/bedrock/internal/testenv"
)

const proxyAccount = "system:serviceaccount:bedrock-system:bedrock-proxy"

func manifestObjects(t *testing.T, path string) []*unstructured.Unstructured {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "manifests", path))
	must(t, err)
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	var objects []*unstructured.Unstructured
	for {
		obj := &unstructured.Unstructured{}
		err := decoder.Decode(&obj.Object)
		if errors.Is(err, io.EOF) {
			return objects
		}
		must(t, err)
		if len(obj.Object) > 0 {
			objects = append(objects, obj)
		}
	}
}

func applyNamed(t *testing.T, c client.Client, path string, names ...string) {
	t.Helper()
	applied := 0
	for _, obj := range manifestObjects(t, path) {
		for _, name := range names {
			if obj.GetName() == name {
				must(t, c.Create(context.Background(), obj))
				applied++
			}
		}
	}
	if applied < len(names) {
		t.Fatalf("%s: applied %d objects of %v", path, applied, names)
	}
}

// policedCluster is an API server with the audit policy and the admission
// policies of an installation, and the rights of the proxy.
func policedCluster(t *testing.T) (admin client.Client, asProxy client.Client, auditLog string) {
	t.Helper()
	dir := t.TempDir()
	policy, err := audit.Policy("Metadata")
	must(t, err)
	must(t, os.WriteFile(filepath.Join(dir, "policy.yaml"), policy, 0o600))
	auditLog = filepath.Join(dir, "audit.log")
	env := &envtest.Environment{CRDDirectoryPaths: testenv.CRDPaths(), ErrorIfCRDPathMissing: true}
	env.ControlPlane.GetAPIServer().Configure().
		Set("audit-policy-file", filepath.Join(dir, "policy.yaml")).
		Set("audit-log-path", auditLog)
	cfg, err := env.Start()
	must(t, err)
	t.Cleanup(func() { _ = env.Stop() })
	admin, err = client.New(cfg, client.Options{Scheme: testScheme(t)})
	must(t, err)
	as := rest.CopyConfig(cfg)
	as.Impersonate = rest.ImpersonationConfig{UserName: proxyAccount}
	asProxy, err = client.New(as, client.Options{Scheme: testScheme(t)})
	must(t, err)

	applyNamed(t, admin, "90-bedrock/network-pod-policy.yaml", "bedrock-network-attachments")
	applyNamed(t, admin, "86-tenancy/85-tenant-pod-network-policy.yaml", "bedrock-tenant-pod-network")
	createObject(t, admin, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "bedrock-tenant-pod-network"},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        "bedrock-tenant-pod-network",
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	})
	applyNamed(t, admin, "86-tenancy/40-workload-policies.yaml", "bedrock-tenant-pods")
	applyRelayPolicy(t, admin)
	applyNamed(t, admin, "88-proxy/10-rbac.yaml", "bedrock-proxy-base")
	createObject(t, admin, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "proxy-under-test"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "bedrock-proxy-base"},
		Subjects:   []rbacv1.Subject{{Kind: "User", APIGroup: rbacv1.GroupName, Name: proxyAccount}},
	})
	return admin, asProxy, auditLog
}

func applyRelayPolicy(t *testing.T, c client.Client) {
	t.Helper()
	for _, obj := range manifestObjects(t, "88-proxy/30-relay-policy.yaml") {
		must(t, c.Create(context.Background(), obj))
	}
}

// refusedBy waits until the API server enforces the policy, then returns its
// answer.
func refusedBy(t *testing.T, try func() error) error {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := try()
		if err != nil {
			return err
		}
		if time.Now().After(deadline) {
			t.Fatal("admitted")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestPortForwardRelaysPassThePoliciesAndNameTheUserInTheAuditLog(t *testing.T) {
	admin, asProxy, auditLog := policedCluster(t)
	ctx := context.Background()
	const ns = "acme-web"
	newProjectNamespace(t, admin, ns)
	createObject(t, admin, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "platform-own"}})
	for _, namespace := range []string{ns, "platform-own"} {
		createObject(t, admin, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "default"}})
	}

	target := forward{user: "bedrock:alice", key: client.ObjectKey{Namespace: ns, Name: "web-1"}, port: 22}
	relayWith := func(change func(*corev1.Pod)) func() error {
		return func() error {
			pod := relayPod(target, "default", testProxyImage)
			change(pod)
			return asProxy.Create(ctx, pod, client.DryRunAll)
		}
	}
	forbidden := map[string]func(*corev1.Pod){
		"another command": func(p *corev1.Pod) { p.Spec.Containers[0].Command = []string{"/bedrock", "operator"} },
		"arguments":       func(p *corev1.Pod) { p.Spec.Containers[0].Args = []string{"x"} },
		"a second container": func(p *corev1.Pod) {
			p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: "b", Image: "x"})
		},
		"no label":        func(p *corev1.Pod) { p.Labels = nil },
		"a token":         func(p *corev1.Pod) { p.Spec.AutomountServiceAccountToken = nil },
		"another account": func(p *corev1.Pod) { p.Spec.ServiceAccountName = "other" },
		"a volume": func(p *corev1.Pod) {
			p.Spec.Volumes = []corev1.Volume{{Name: "v", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "s"}}}}
		},
		"the host network":     func(p *corev1.Pod) { p.Spec.HostNetwork = true },
		"privilege escalation": func(p *corev1.Pod) { p.Spec.Containers[0].SecurityContext.AllowPrivilegeEscalation = nil },
		"a capability": func(p *corev1.Pod) {
			p.Spec.Containers[0].SecurityContext.Capabilities.Add = []corev1.Capability{"NET_ADMIN"}
		},
		"root":                     func(p *corev1.Pod) { p.Spec.SecurityContext.RunAsNonRoot = nil },
		"no end":                   func(p *corev1.Pod) { p.Spec.ActiveDeadlineSeconds = nil },
		"a host":                   func(p *corev1.Pod) { p.Spec.NodeName = "n1" },
		"another namespace's net":  func(p *corev1.Pod) { p.Annotations["v1.multus-cni.io/default-network"] = "other/default" },
		"no network":               func(p *corev1.Pod) { delete(p.Annotations, "v1.multus-cni.io/default-network") },
		"a second network":         func(p *corev1.Pod) { p.Annotations["k8s.v1.cni.cncf.io/networks"] = "other/default" },
		"another network's fabric": func(p *corev1.Pod) { p.Annotations["default.other.fabric.cloudyfolks.io/ip_address"] = "10.0.0.1" },
		"a primary fabric subnet":  func(p *corev1.Pod) { p.Annotations["fabric.cloudyfolks.io/logical_switch"] = "ovn-default" },
		"a plain namespace": func(p *corev1.Pod) {
			p.Namespace = "platform-own"
			p.Annotations = map[string]string{"v1.multus-cni.io/default-network": "platform-own/default"}
		},
	}
	err := refusedBy(t, relayWith(forbidden["another command"]))
	if !strings.Contains(err.Error(), "bedrock-port-forward-relay") {
		t.Fatalf("another command: %v", err)
	}
	for what, change := range forbidden {
		if err := relayWith(change)(); err == nil || !strings.Contains(err.Error(), "denied") {
			t.Errorf("a relay with %s: %v", what, err)
		}
	}
	if err := relayWith(func(*corev1.Pod) {})(); err != nil {
		t.Fatalf("the relay pod itself: %v", err)
	}

	other := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "mine"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "registry.test/probe:1"}}},
	}
	// envtest.Start gives an administrator in system:masters, which the tenant
	// policies leave alone.
	createObject(t, admin, other)
	if err := asProxy.Delete(ctx, other.DeepCopy()); err == nil || !strings.Contains(err.Error(), "bedrock-port-forward-relay") {
		t.Fatalf("the proxy deletes a pod that is not a relay: %v", err)
	}

	// The whole handler, with the rights of the proxy.
	createVM(t, admin, ns, "web-1", noMutation)
	vm := getVM(t, admin, ns, "web-1")
	updateStatus(t, admin, &vm, func(vm *computev1.VirtualMachine) {
		vm.Status.Phase = computev1.VMPhaseRunning
		vm.Status.Addresses = []computev1.VMAddress{{Subnet: "default", IP: "127.0.0.1"}}
	})
	forwarder := NewForwarder(&rest.Config{}, proxyPod(t, admin))
	forwarder.Exec = func(_ context.Context, _ client.ObjectKey, command []string, stdin io.Reader, stdout io.Writer) error {
		_, _ = io.WriteString(stdout, "ok\n")
		_, err := bufio.NewReader(stdin).ReadString('\n')
		return err
	}
	fakeKubelet(t, admin, ns)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(proxy.WithUser(r.Context(), proxy.User{Name: "bedrock:alice"}))
		forwarder.Handle(r.Context(), asProxy, client.ObjectKey{Namespace: ns, Name: "web-1"}, w, r)
	}))
	defer server.Close()
	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"?port="+strconv.Itoa(2222), nil)
	if err != nil {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("%v %s", err, body)
	}
	_ = conn.Close()

	want := map[string]string{
		"bedrock-port-forward-relay/user":            "bedrock:alice",
		"bedrock-port-forward-relay/virtual-machine": ns + "/web-1",
		"bedrock-port-forward-relay/port":            "2222",
	}
	deadline := time.Now().Add(10 * time.Second)
	for !audited(t, auditLog, want) {
		if time.Now().After(deadline) {
			t.Fatalf("no audit event of a pod creation carries %v", want)
		}
		time.Sleep(200 * time.Millisecond)
	}
	deadline = time.Now().Add(10 * time.Second)
	for len(relayPods(t, admin, ns)) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the proxy cannot delete its relay pod")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func audited(t *testing.T, path string, want map[string]string) bool {
	t.Helper()
	raw, err := os.ReadFile(path)
	must(t, err)
	for _, line := range bytes.Split(raw, []byte("\n")) {
		var event struct {
			Verb      string `json:"verb"`
			ObjectRef struct {
				Resource string `json:"resource"`
			} `json:"objectRef"`
			Annotations map[string]string `json:"annotations"`
		}
		if json.Unmarshal(line, &event) != nil || event.Verb != "create" || event.ObjectRef.Resource != "pods" {
			continue
		}
		matched := 0
		for key, value := range want {
			if event.Annotations[key] == value {
				matched++
			}
		}
		if matched == len(want) {
			return true
		}
	}
	return false
}
