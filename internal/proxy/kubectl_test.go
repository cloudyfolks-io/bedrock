package proxy

import (
	"bufio"
	"context"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// kubectlHarness is a kubectl whose kubeconfig names the proxy.
type kubectlHarness struct {
	binary     string
	front      *httptest.Server
	kubeconfig string
	home       string
}

// serveKubectl serves the whole proxy with TLS and HTTP/2, as Traefik reaches
// it, and answers on the API name whatever name the client used.
func serveKubectl(t *testing.T) *httptest.Server {
	t.Helper()
	inner := newServerFixture(t, "lab.example").front.Config.Handler
	front := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = "api.lab.example"
		inner.ServeHTTP(w, r)
	}))
	front.EnableHTTP2 = true
	front.StartTLS()
	t.Cleanup(front.Close)
	return front
}

func writeConfig(t *testing.T, path string, front *httptest.Server, user *clientcmdapi.AuthInfo) {
	t.Helper()
	config := clientcmdapi.NewConfig()
	config.Clusters["bedrock"] = &clientcmdapi.Cluster{Server: front.URL, CertificateAuthorityData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: front.Certificate().Raw})}
	config.AuthInfos["bedrock"] = user
	config.Contexts["bedrock"] = &clientcmdapi.Context{Cluster: "bedrock", AuthInfo: "bedrock", Namespace: "default"}
	config.CurrentContext = "bedrock"
	if err := clientcmd.WriteToFile(*config, path); err != nil {
		t.Fatal(err)
	}
}

// newKubectl uses the kubectl of the test API server, or the one that
// BEDROCK_TEST_KUBECTL names, to try another version.
func newKubectl(t *testing.T) kubectlHarness {
	t.Helper()
	binary := os.Getenv("BEDROCK_TEST_KUBECTL")
	if binary == "" {
		binary = filepath.Join(os.Getenv("KUBEBUILDER_ASSETS"), "kubectl")
	}
	if _, err := os.Stat(binary); err != nil {
		t.Skipf("no kubectl: %v", err)
	}
	k := kubectlHarness{binary: binary, front: serveKubectl(t), home: t.TempDir()}
	k.kubeconfig = filepath.Join(k.home, "kubeconfig")
	writeConfig(t, k.kubeconfig, k.front, &clientcmdapi.AuthInfo{Token: "jwt.shaped.admin"})
	return k
}

func (k kubectlHarness) command(ctx context.Context, env []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, k.binary, args...)
	cmd.Env = append([]string{"HOME=" + k.home, "PATH=" + os.Getenv("PATH"), "KUBECONFIG=" + k.kubeconfig}, env...)
	cmd.WaitDelay = time.Second
	return cmd
}

func (k kubectlHarness) try(t *testing.T, env []string, stdin string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := k.command(ctx, env, args...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (k kubectlHarness) run(t *testing.T, args ...string) string {
	t.Helper()
	out, err := k.try(t, nil, "", args...)
	if err != nil {
		t.Fatalf("kubectl %.200s: %v: %.2000s", strings.Join(args, " "), err, out)
	}
	return out
}

func (k kubectlHarness) apply(t *testing.T, manifest string, args ...string) string {
	t.Helper()
	out, err := k.try(t, nil, manifest, append([]string{"apply", "-f", "-"}, args...)...)
	if err != nil {
		t.Fatalf("kubectl apply: %v: %.2000s", err, out)
	}
	return out
}

// start runs a command that stays, and returns its lines.
func (k kubectlHarness) start(t *testing.T, env []string, args ...string) (<-chan string, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	cmd := k.command(ctx, env, args...)
	reader, writer := io.Pipe()
	cmd.Stdout, cmd.Stderr = writer, writer
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines, done := make(chan string, 64), make(chan error, 1)
	go func() {
		err := cmd.Wait()
		_ = writer.Close()
		done <- err
	}()
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(reader)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
	}()
	return lines, done
}

func lineWith(t *testing.T, lines <-chan string, want string) string {
	t.Helper()
	timeout := time.After(30 * time.Second)
	seen := []string{}
	for {
		select {
		case line, open := <-lines:
			if !open {
				t.Fatalf("no line with %q: %q", want, seen)
			}
			if strings.Contains(line, want) {
				return line
			}
			seen = append(seen, line)
		case <-timeout:
			t.Fatalf("no line with %q: %q", want, seen)
		}
	}
}

func configMapManifest(name string, size int) string {
	var data strings.Builder
	for i := 0; data.Len() < size; i++ {
		fmt.Fprintf(&data, "  key-%d: %s\n", i, strings.Repeat("x", 1000))
	}
	return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\ndata:\n" + data.String()
}

func shortWatches(t *testing.T, limit time.Duration) {
	t.Helper()
	previous := watchLimit
	watchLimit = limit
	t.Cleanup(func() { watchLimit = previous })
}

// The SPDY cases are what kubectl before 1.30 and many client-go tools do.
var streamProtocols = map[string][]string{
	"websocket": {"KUBECTL_REMOTE_COMMAND_WEBSOCKETS=true", "KUBECTL_PORT_FORWARD_WEBSOCKETS=true"},
	"spdy":      {"KUBECTL_REMOTE_COMMAND_WEBSOCKETS=false", "KUBECTL_PORT_FORWARD_WEBSOCKETS=false"},
}

func TestKubectlThroughTheProxy(t *testing.T) {
	checkAccessEvery(t, 500*time.Millisecond)
	k := newKubectl(t)
	kubelet := newFakeKubelet(t)
	kubelet.runPod(t, "default", "shell")

	t.Run("discovery and access", func(t *testing.T) {
		mustContain(t, "version", k.run(t, "version"), "Server Version")
		// docs/proxy.md names the paths that the proxy does not serve.
		for _, path := range []string{"/livez", "/metrics", "/openid/v1/jwks"} {
			if out, err := k.try(t, nil, "", "get", "--raw", path); err == nil || !strings.Contains(out, "NotFound") {
				t.Errorf("get --raw %s: %v: %.200s", path, err, out)
			}
		}
		mustContain(t, "api-resources", k.run(t, "api-resources"), "virtualmachines")
		mustContain(t, "explain", k.run(t, "explain", "pods.spec.containers"), "image")
		mustContain(t, "explain a Bedrock kind", k.run(t, "explain", "virtualmachines.compute.cloudyfolks.io.spec"), "FIELD")
		mustContain(t, "can-i", k.run(t, "auth", "can-i", "create", "pods"), "yes")
		mustContain(t, "whoami", k.run(t, "auth", "whoami"), "kubectl-admin")
		mustContain(t, "impersonation", k.run(t, "auth", "whoami", "--as=someone", "--as-group=team"), "someone")
		if out, err := k.try(t, nil, "", "auth", "can-i", "create", "pods", "--as=nobody"); err == nil {
			t.Fatalf("an impersonated user without rights: %s", out)
		}
	})

	t.Run("objects", func(t *testing.T) {
		// Client-side apply keeps the object in an annotation of at most 256 KiB.
		k.apply(t, configMapManifest("applied", 200_000))
		k.apply(t, configMapManifest("applied", 220_000))
		k.apply(t, configMapManifest("server-side", 900_000), "--server-side")
		mustContain(t, "get", k.run(t, "get", "configmap", "server-side", "-o", "yaml"), "key-800:")
		k.run(t, "patch", "configmap", "applied", "--type=merge", "-p", `{"data":{"ready":"yes"}}`)
		mustContain(t, "wait", k.run(t, "wait", "configmap/applied", "--for=jsonpath={.data.ready}=yes", "--timeout=30s"), "met")
	})

	// The proxy ends each watch after a time. These commands open the next one.
	t.Run("delete, wait and rollout status outlast a watch", func(t *testing.T) {
		shortWatches(t, time.Second)
		held := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "held", Namespace: "default", Finalizers: []string{"example.com/hold"}}}
		rollout := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "rollout", Namespace: "default"},
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "rollout"}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "rollout"}},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "main"}}},
				},
			},
		}
		createIfMissing(t, held, rollout)
		deleted, deleteDone := k.start(t, nil, "delete", "configmap", "held", "--wait", "--timeout=30s")
		lineWith(t, deleted, "deleted")
		_, waitDone := k.start(t, nil, "wait", "deployment/rollout", "--for=condition=Available", "--timeout=30s")
		_, statusDone := k.start(t, nil, "rollout", "status", "deployment/rollout", "--timeout=30s")
		time.Sleep(3 * time.Second)
		patch := client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"finalizers":null}}`))
		if err := testClient.Patch(context.Background(), held, patch); err != nil {
			t.Fatal(err)
		}
		rollout.Status = appsv1.DeploymentStatus{
			ObservedGeneration: rollout.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1,
			Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue}},
		}
		if err := testClient.Status().Update(context.Background(), rollout); err != nil {
			t.Fatal(err)
		}
		for what, done := range map[string]<-chan error{"delete --wait": deleteDone, "wait": waitDone, "rollout status": statusDone} {
			if err := <-done; err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		}
	})

	t.Run("get -w ends when the proxy ends the watch", func(t *testing.T) {
		shortWatches(t, 3*time.Second)
		createIfMissing(t, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "watched", Namespace: "default"}})
		started := time.Now()
		lines, done := k.start(t, nil, "get", "configmap", "watched", "-w")
		lineWith(t, lines, "watched")
		if err := <-done; err != nil || time.Since(started) > 20*time.Second {
			t.Fatalf("get -w: %v after %s", err, time.Since(started))
		}
	})

	t.Run("logs", func(t *testing.T) {
		mustContain(t, "logs", k.run(t, "logs", "shell"), "the first line")
		lines, done := k.start(t, nil, "logs", "-f", "shell")
		lineWith(t, lines, "the first line")
		kubelet.release <- struct{}{}
		lineWith(t, lines, logLater)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})

	for protocol, env := range streamProtocols {
		t.Run("exec, attach, cp and port-forward with "+protocol, func(t *testing.T) {
			input := strings.Repeat("0123456789abcdef", 1<<16)
			if out, err := k.try(t, env, input, "exec", "-i", "shell", "--", "wc", "-c"); err != nil || !strings.Contains(out, fmt.Sprint(len(input))) {
				t.Fatalf("exec: %v: %.600s", err, out)
			}
			if out, err := k.try(t, env, "", "exec", "shell", "--", "sh", "-c", "exit 7"); err == nil || !strings.Contains(out, "exit code 7") {
				t.Fatalf("exit code: %v: %s", err, out)
			}
			if out, err := k.try(t, env, "typed\n", "attach", "-i", "shell"); err != nil || !strings.Contains(out, "typed") {
				t.Fatalf("attach: %v: %.600s", err, out)
			}

			from, inPod, back := filepath.Join(k.home, "from-"+protocol), filepath.Join(t.TempDir(), "in-pod"), filepath.Join(k.home, "back-"+protocol)
			if err := os.WriteFile(from, []byte(input), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"cp", from, "shell:" + inPod}, {"cp", "shell:" + inPod, back}} {
				if out, err := k.try(t, env, "", args...); err != nil {
					t.Fatalf("%v: %v: %.600s", args, err, out)
				}
			}
			if copied, err := os.ReadFile(back); err != nil || string(copied) != input {
				t.Fatalf("cp: %d bytes, %v", len(copied), err)
			}

			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			app := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "from the pod") })}
			go func() { _ = app.Serve(listener) }()
			defer app.Close()
			_, port, err := net.SplitHostPort(listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			lines, _ := k.start(t, env, "port-forward", "pod/shell", ":"+port, "-v=6")
			local := regexp.MustCompile(`127\.0\.0\.1:\d+`).FindString(lineWith(t, lines, "Forwarding from 127.0.0.1"))
			response, err := (&http.Client{Timeout: 20 * time.Second}).Get("http://" + local)
			if err != nil {
				for {
					select {
					case line := <-lines:
						t.Log(line)
					default:
						t.Fatal(err)
					}
				}
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil || string(body) != "from the pod" {
				t.Fatalf("port-forward: %q, %v", body, err)
			}
		})
	}

	for protocol, env := range streamProtocols {
		t.Run("an open stream ends with the right over "+protocol, func(t *testing.T) {
			role := &rbacv1.Role{
				ObjectMeta: metav1.ObjectMeta{Name: "shell-" + protocol, Namespace: "default"},
				Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods", "pods/log", "pods/exec"}, Verbs: []string{"get", "create"}}},
			}
			binding := &rbacv1.RoleBinding{
				ObjectMeta: role.ObjectMeta,
				RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: role.Name},
				Subjects:   []rbacv1.Subject{{APIGroup: "rbac.authorization.k8s.io", Kind: "User", Name: "leaving-" + protocol}},
			}
			createIfMissing(t, role, binding)
			as := "--as=leaving-" + protocol
			execLines, execDone := k.start(t, env, "exec", as, "shell", "--", "sh", "-c", "echo inside; sleep 45")
			lineWith(t, execLines, "inside")
			logLines, logDone := k.start(t, env, "logs", as, "-f", "shell")
			lineWith(t, logLines, "the first line")
			if err := testClient.Delete(context.Background(), binding); err != nil {
				t.Fatal(err)
			}
			for what, done := range map[string]<-chan error{"exec": execDone, "logs -f": logDone} {
				select {
				case <-done:
				case <-time.After(20 * time.Second):
					t.Fatalf("%s stays open after the right is gone", what)
				}
			}
		})
	}

	t.Run("a client certificate does not pass", func(t *testing.T) {
		other := k
		other.kubeconfig = filepath.Join(t.TempDir(), "kubeconfig")
		certificate, key := clientCertificatePEM(t)
		writeConfig(t, other.kubeconfig, k.front, &clientcmdapi.AuthInfo{ClientCertificateData: certificate, ClientKeyData: key})
		out, err := other.try(t, nil, "", "get", "pods")
		if err == nil {
			t.Fatalf("a client certificate got an answer: %s", out)
		}
		mustContain(t, "client certificate", out, "logged in")
	})
}

// Argo CD and controllers hold many watches on one HTTP/2 connection, more than
// one such connection carries to the proxy or from it to the API server.
func TestManyWatchesThroughTheProxy(t *testing.T) {
	front := serveKubectl(t)
	config := &rest.Config{
		Host: front.URL, BearerToken: "jwt.shaped.admin", QPS: -1,
		TLSClientConfig: rest.TLSClientConfig{CAData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: front.Certificate().Raw})},
	}
	clients, err := kubernetes.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	configMaps := clients.CoreV1().ConfigMaps("default")
	watches := make([]watch.Interface, 400)
	for i := range watches {
		if watches[i], err = configMaps.Watch(ctx, metav1.ListOptions{LabelSelector: "many=watches"}); err != nil {
			t.Fatalf("watch %d: %v", i, err)
		}
		defer watches[i].Stop()
	}
	createIfMissing(t, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "seen-by-all", Namespace: "default", Labels: map[string]string{"many": "watches"}}})
	for i, open := range watches {
		select {
		case event, ok := <-open.ResultChan():
			if !ok || event.Type != watch.Added {
				t.Fatalf("watch %d: %v %v", i, ok, event.Type)
			}
		case <-ctx.Done():
			t.Fatalf("watch %d saw nothing", i)
		}
	}

	// An informer goes on when the proxy ends its watches.
	shortWatches(t, time.Second)
	factory := informers.NewSharedInformerFactoryWithOptions(clients, 0, informers.WithNamespace("default"))
	added := make(chan string, 1000)
	if _, err := factory.Core().V1().ConfigMaps().Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) { added <- obj.(*corev1.ConfigMap).Name },
	}); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	defer factory.Shutdown()
	defer close(stop)
	factory.Start(stop)
	factory.WaitForCacheSync(stop)
	time.Sleep(3 * watchLimit)
	createIfMissing(t, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "seen-later", Namespace: "default"}})
	for {
		select {
		case name := <-added:
			if name == "seen-later" {
				return
			}
		case <-ctx.Done():
			t.Fatal("the informer saw nothing after its first watch")
		}
	}
}
