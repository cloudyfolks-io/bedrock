//go:build e2e

package authn

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/saxess/saxesstest"
)

const (
	saxessNamespace = "saxess"
	probeTenant     = "saxesse2e"
	probeProject    = "probe"
	probeNamespace  = probeTenant + "-" + probeProject
	probePod        = "saxess-probe"
	saxessCSP       = "default-src 'none'; sandbox"
)

// The flow itself is internal/saxess/saxesstest, which also runs against the
// processes in a test. Here are only the parts that need an installation.
func TestSAxessAddon(t *testing.T) {
	e := setupEnv(t)
	address := "saxess." + e.host
	ctx := context.Background()

	var secret corev1.Secret
	if err := e.k8s.Get(ctx, client.ObjectKey{Namespace: "cert-manager", Name: "bedrock-ca"}, &secret); err != nil {
		t.Fatalf("read bedrock-ca: %v", err)
	}
	roots := e.roots.Clone()
	roots.AppendCertsFromPEM(secret.Data["ca.crt"])
	transport := trustingTransport(roots)
	var console corev1.Secret
	if err := e.k8s.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: "bedrock-console-client"}, &console); err != nil {
		t.Fatalf("read the console client secret: %v", err)
	}
	docs, err := os.ReadFile("docs/authn.md")
	if err != nil {
		t.Fatalf("the test runs at the root of the repository: %v", err)
	}
	if enabled := kubectlDo(t, "get", "addon", "saxess", "-o", "jsonpath={.spec.enabled}"); enabled != "false" {
		t.Fatalf("the add-on is not off by default: enabled %q", enabled)
	}

	public := &http.Client{
		Transport: transport, Timeout: requestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	budgets := map[string]*attemptBudget{}
	saxesstest.Run(t, saxesstest.Installation{
		Host:          e.host,
		Transport:     transport,
		Kube:          e.k8s,
		ConsoleSecret: string(console.Data["clientSecret"]),
		Docs:          docs,
		Admin: func(args ...string) (string, error) {
			result := runCommand("kubectl", os.Environ(), append([]string{"-n", saxessNamespace, "exec", "deploy/saxess", "--", "/bedrock", "saxess"}, args...)...)
			if result.err != nil {
				return result.stdout + result.stderr, result.err
			}
			return result.stdout, nil
		},
		Toggle: func(t *testing.T, on bool) { toggleSAxess(t, e, transport, public, address, on) },
		Now:    time.Now,
		Expire: func(t *testing.T, deadline time.Time) {
			wait := time.Until(deadline) + 2*time.Second
			t.Logf("waiting %s for the request to expire", wait.Round(time.Second))
			time.Sleep(wait)
		},
		Enabled: func(t *testing.T) {
			requireSAxessPods(t, e)
			requireOnlyMobilePaths(t, public, address)
			requireClosedPorts(t, address)
			requireOwnSecretOnly(t)
			requireClosedToPods(t, e)
		},
		Answered: requireAddonHeaders,
		Attempt: func(t *testing.T, username string) {
			if budgets[username] == nil {
				budgets[username] = &attemptBudget{}
			}
			budgets[username].await(t)
			budgets[username].record(time.Now())
		},
	})
}

// toggleSAxess turns the add-on on or off as the docs say and waits until the
// cluster and Traefik follow.
func toggleSAxess(t *testing.T, e env, transport *http.Transport, public *http.Client, address string, on bool) {
	t.Helper()
	// Without credentials the add-on answers 401.
	mobile := func() int {
		response, err := public.Post("https://"+address+saxesstest.PathRequests, "", nil)
		if err != nil {
			return 0
		}
		_ = response.Body.Close()
		return response.StatusCode
	}
	exists := func() bool {
		return runCommand("kubectl", os.Environ(), "-n", saxessNamespace, "get", "deployment/saxess").err == nil
	}
	// Whenever it is turned off, it has run without a restart, so the probes
	// pass under the NetworkPolicy.
	if !on && exists() && !t.Failed() {
		requireSAxessPods(t, e)
	}
	patch := `{"spec":{"enabled":false}}`
	if on {
		patch = `{"spec":{"enabled":true}}`
	}
	kubectlDo(t, "patch", "addon", "saxess", "--type", "merge", "-p", patch)
	if !on {
		eventually(t, "the add-on is gone", func() bool { return !exists() })
		kubectlDo(t, "-n", saxessNamespace, "wait", "--for=delete", "pod", "-l", "app=saxess", "--timeout=180s")
		eventually(t, "the mobile paths are gone", func() bool { return saxesstest.Unrouted(transport, address) })
		kubectlDo(t, "-n", saxessNamespace, "get", "secret/saxess-state")
		return
	}
	eventually(t, "the add-on is applied", exists)
	kubectlDo(t, "-n", saxessNamespace, "wait", "--for=condition=Ready", "certificate/saxess-tls", "certificate/saxess-public", "--timeout=180s")
	kubectlDo(t, "-n", saxessNamespace, "rollout", "status", "deployment/saxess", "--timeout=180s")
	eventually(t, "Traefik routes the mobile paths", func() bool { return mobile() == http.StatusUnauthorized })
	// A sign-in while the add-on was off looked for its Service. CoreDNS
	// answers "no such host" from its cache for 30 s after that.
	var service corev1.Service
	if err := e.k8s.Get(context.Background(), client.ObjectKey{Namespace: saxessNamespace, Name: "saxess"}, &service); err != nil {
		t.Fatalf("read the service: %v", err)
	}
	time.Sleep(time.Until(service.CreationTimestamp.Add(35 * time.Second)))
}

func requireSAxessPods(t *testing.T, e env) []corev1.Pod {
	t.Helper()
	ctx := context.Background()
	var deployment appsv1.Deployment
	if err := e.k8s.Get(ctx, client.ObjectKey{Namespace: saxessNamespace, Name: "saxess"}, &deployment); err != nil {
		t.Fatalf("read the deployment: %v", err)
	}
	var pods corev1.PodList
	if err := e.k8s.List(ctx, &pods, client.InNamespace(saxessNamespace), client.MatchingLabels{"app": "saxess"}); err != nil {
		t.Fatalf("list the pods: %v", err)
	}
	if deployment.Status.ReadyReplicas != 2 || len(pods.Items) != 2 {
		t.Fatalf("%d ready replicas and %d pods, want 2", deployment.Status.ReadyReplicas, len(pods.Items))
	}
	for _, pod := range pods.Items {
		for _, container := range pod.Status.ContainerStatuses {
			if !container.Ready || container.RestartCount != 0 {
				t.Fatalf("pod %s: ready %t after %d restarts", pod.Name, container.Ready, container.RestartCount)
			}
		}
	}
	kubectlDo(t, "-n", saxessNamespace, "get", "networkpolicy/saxess")
	return pods.Items
}

func requireAddonHeaders(t *testing.T, response *http.Response) {
	t.Helper()
	header := response.Header
	if header.Get("Content-Security-Policy") != saxessCSP || header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("%s: headers %v", response.Request.URL, header)
	}
	for _, name := range []string{"Set-Cookie", "Location", "Refresh", "Clear-Site-Data"} {
		if values := header.Values(name); len(values) != 0 {
			t.Fatalf("%s: header %s %q", response.Request.URL, name, values)
		}
	}
}

// requireOnlyMobilePaths asks the address of the add-on for its own paths and
// for those that it must not serve, over HTTPS and HTTP.
func requireOnlyMobilePaths(t *testing.T, public *http.Client, address string) {
	t.Helper()
	others := []string{
		"/", "/healthz", "/readyz", "/v1/subjects/x", "/v1/challenges/x", "/v1/subjects/x/enrolments",
		saxesstest.PathRegister + "/", "/api/employees", "/api/v1/login/challenge",
	}
	for _, path := range slices.Concat(saxesstest.MobilePaths(), others) {
		mobile := slices.Contains(saxesstest.MobilePaths(), path)
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete} {
			response := sendTo(t, public, method, "https://"+address+path)
			switch {
			case !mobile && response.StatusCode != http.StatusNotFound:
				t.Fatalf("%s https %s: %d, want 404", method, path, response.StatusCode)
			case mobile && method == http.MethodPost && response.StatusCode != http.StatusUnauthorized:
				t.Fatalf("%s https %s: %d, want 401", method, path, response.StatusCode)
			case mobile:
				requireAddonHeaders(t, response)
			}
			plain := sendTo(t, public, method, "http://"+address+path)
			if (plain.StatusCode != http.StatusMovedPermanently && plain.StatusCode != http.StatusPermanentRedirect) ||
				!strings.HasPrefix(plain.Header.Get("Location"), "https://") {
				t.Fatalf("%s http %s: %d %q, want a redirect to HTTPS", method, path, plain.StatusCode, plain.Header.Get("Location"))
			}
		}
	}
}

func sendTo(t *testing.T, c *http.Client, method, url string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	return response
}

// requireClosedPorts finds neither the factor API nor the health port on the
// address. Something else of the host may listen on such a port.
func requireClosedPorts(t *testing.T, address string) {
	t.Helper()
	services := kubectlDo(t, "-n", saxessNamespace, "get", "services", "-o", "jsonpath={.items[*].spec.type}")
	if services != "ClusterIP" {
		t.Fatalf("the Services of the add-on are %q, want one ClusterIP", services)
	}
	for _, port := range []string{"8443", "8444", "8081"} {
		target := net.JoinHostPort(address, port)
		conn, err := net.DialTimeout("tcp", target, 5*time.Second)
		if err != nil {
			continue
		}
		_ = conn.Close()
		// The names of the certificate show the add-on, whatever it asks of a client.
		secured, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", target, &tls.Config{InsecureSkipVerify: true})
		if err == nil {
			names := secured.ConnectionState().PeerCertificates[0].DNSNames
			_ = secured.Close()
			if slices.Contains(names, "saxess.saxess.svc") {
				t.Fatalf("%s answers with the certificate of the add-on", target)
			}
		}
		plain := &http.Client{Timeout: 5 * time.Second}
		if response, err := plain.Get("http://" + target + "/readyz"); err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				t.Fatalf("%s answers /readyz", target)
			}
		}
	}
}

func requireOwnSecretOnly(t *testing.T) {
	t.Helper()
	as := func(args ...string) commandResult {
		return runCommand("kubectl", os.Environ(), append([]string{"--as=system:serviceaccount:saxess:saxess"}, args...)...)
	}
	if result := as("-n", saxessNamespace, "get", "secret/saxess-state", "-o", "name"); result.err != nil {
		t.Fatalf("the add-on cannot read its state: %v: %s", result.err, result.stderr)
	}
	for _, args := range [][]string{
		{"-n", saxessNamespace, "get", "secret/saxess-tls"},
		{"-n", saxessNamespace, "get", "secret/saxess-public-tls"},
		{"-n", saxessNamespace, "get", "secrets"},
		{"-n", release.SystemNamespace, "get", "secret/bedrock-console-client"},
		{"get", "secrets", "--all-namespaces"},
	} {
		if result := as(append(args, "-o", "name")...); result.err == nil || !strings.Contains(result.stderr, "Forbidden") {
			t.Fatalf("the add-on can %v: %v: %s%s", args, result.err, result.stdout, result.stderr)
		}
	}
}

// requireClosedToPods connects to the add-on from a pod of the platform and from
// a pod of a tenant. A pod that a tenant makes itself runs in the cluster network
// too, so the NetworkPolicy leaves both only the health port.
func requireClosedToPods(t *testing.T, e env) {
	t.Helper()
	var targets []string
	for _, pod := range requireSAxessPods(t, e) {
		targets = append(targets, pod.Status.PodIP+" 8443", pod.Status.PodIP+" 8444", pod.Status.PodIP+" 8081")
	}
	service := kubectlDo(t, "-n", saxessNamespace, "get", "service/saxess", "-o", "jsonpath={.spec.clusterIP}")
	targets = append(targets, service+" 8443", service+" 8444")
	probe := func(namespace, pod string) []string {
		script := `for target in "$@"; do set -- $target; if timeout 5 bash -c "</dev/tcp/$1/$2" 2>/dev/null; then echo "$1 $2"; fi; done; echo done`
		out := kubectlDo(t, append([]string{"-n", namespace, "exec", pod, "--", "bash", "-c", script, "probe"}, targets...)...)
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if lines[len(lines)-1] != "done" {
			t.Fatalf("probe from %s: %q", namespace, out)
		}
		return lines[:len(lines)-1]
	}

	control := probe("authn-e2e", "deploy/openldap")
	var health []string
	for _, target := range targets {
		if strings.HasSuffix(target, " 8081") {
			health = append(health, target)
		}
	}
	if !slices.Equal(control, health) {
		t.Fatalf("a pod of the platform reaches %v, want only the health port %v", control, health)
	}

	apply := func(manifest string) {
		t.Helper()
		cmd := exec.Command("kubectl", "apply", "-f", "-")
		cmd.Stdin = strings.NewReader(manifest)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("kubectl apply: %v: %s", err, out)
		}
	}
	t.Cleanup(func() {
		for _, object := range [][]string{{"project", probeProject}, {"tenant", probeTenant}} {
			if result := runCommand("kubectl", os.Environ(), "delete", object[0], object[1], "--ignore-not-found", "--timeout=180s"); result.err != nil {
				t.Errorf("delete the %s of the probe: %v: %s", object[0], result.err, result.stderr)
			}
		}
	})
	apply(`apiVersion: iam.cloudyfolks.io/v1alpha1
kind: Tenant
metadata:
  name: ` + probeTenant + `
spec:
  displayName: sAxess probe
  network:
    vpcCIDR: 10.111.0.0/16
`)
	kubectlDo(t, "wait", "--for=condition=Ready", "tenant/"+probeTenant, "--timeout=300s")
	apply(`apiVersion: iam.cloudyfolks.io/v1alpha1
kind: Project
metadata:
  name: ` + probeProject + `
spec:
  tenantRef: ` + probeTenant + `
  displayName: sAxess probe
`)
	kubectlDo(t, "wait", "--for=condition=Ready", "project/"+probeProject, "--timeout=300s")
	image := kubectlDo(t, "-n", "authn-e2e", "get", "deployment/openldap", "-o", "jsonpath={.spec.template.spec.containers[0].image}")
	apply(`apiVersion: v1
kind: Pod
metadata:
  name: ` + probePod + `
  namespace: ` + probeNamespace + `
spec:
  terminationGracePeriodSeconds: 0
  containers:
    - name: probe
      image: ` + image + `
      imagePullPolicy: IfNotPresent
      command: ["sleep", "600"]
      resources:
        requests: {cpu: 10m, memory: 16Mi}
        limits: {cpu: 100m, memory: 64Mi}
`)
	kubectlDo(t, "-n", probeNamespace, "wait", "--for=condition=Ready", "pod/"+probePod, "--timeout=180s")
	if reached := probe(probeNamespace, probePod); !slices.Equal(reached, health) {
		t.Fatalf("a pod of a tenant reaches %v, want only the health port %v", reached, health)
	}
}
