package compute

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/proxy"
)

// cluster is an API server that answers everything with OK, as the one that
// RegisterSubresources finds. It returns the User-Agents of the requests.
func cluster(t *testing.T) func() []string {
	t.Helper()
	var mu sync.Mutex
	var agents []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		agents = append(agents, r.UserAgent())
		_, _ = io.WriteString(w, "a line\n")
	}))
	t.Cleanup(server.Close)
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	must(t, os.WriteFile(kubeconfig, []byte("apiVersion: v1\nkind: Config\ncurrent-context: test\nclusters: [{name: test, cluster: {server: \""+server.URL+"\"}}]\ncontexts: [{name: test, context: {cluster: test, user: test}}]\nusers: [{name: test, user: {token: t}}]\n"), 0o600))
	t.Setenv("KUBECONFIG", kubeconfig)
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return agents
	}
}

func objectScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	must(t, clientgoscheme.AddToScheme(s))
	must(t, bedrockapi.AddToScheme(s))
	return s
}

func TestSubresourcesNameTheActorToKubeVirt(t *testing.T) {
	agents := cluster(t)
	reg := proxy.NewSubresources()
	must(t, RegisterSubresources(reg))
	vm := &computev1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Namespace: "acme-web", Name: "vm1"}, Status: computev1.VirtualMachineStatus{Phase: computev1.VMPhaseRunning}}
	c := fake.NewClientBuilder().WithScheme(objectScheme(t)).WithObjects(vm).Build()
	handler, _ := reg.Lookup("virtualmachines", "restart")
	ctx := proxy.WithUserAgent(context.Background(), "bedrock-proxy actor=bedrock:alice")
	answer := httptest.NewRecorder()
	handler(ctx, c, client.ObjectKeyFromObject(vm), answer, httptest.NewRequest(http.MethodPost, "/x", nil))
	if got := agents(); answer.Code != http.StatusAccepted || !slices.Equal(got, []string{"bedrock-proxy actor=bedrock:alice"}) {
		t.Fatalf("%d %q", answer.Code, got)
	}
}
