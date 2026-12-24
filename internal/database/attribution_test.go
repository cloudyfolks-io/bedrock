package database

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

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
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

func TestTheLogsSubresourceNamesTheActor(t *testing.T) {
	agents := cluster(t)
	reg := proxy.NewSubresources()
	must(t, RegisterSubresources(reg))
	db := &databasev1.Database{ObjectMeta: metav1.ObjectMeta{Namespace: "acme-web", Name: "shop", UID: "db-uid"}}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: PlatformNamespace, Name: "db-pod", Labels: TargetFor(db.Spec.Engine, Name(db.UID)).Selector},
		Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	c := fake.NewClientBuilder().WithScheme(objectScheme(t)).WithObjects(db, pod).Build()
	handler, _ := reg.Lookup("databases", "logs")
	ctx := proxy.WithUserAgent(context.Background(), "bedrock-proxy actor=bedrock:alice")
	answer := httptest.NewRecorder()
	handler(ctx, c, client.ObjectKeyFromObject(db), answer, httptest.NewRequest(http.MethodGet, "/x", nil))
	if got := agents(); answer.Code != http.StatusOK || !slices.Equal(got, []string{"bedrock-proxy actor=bedrock:alice"}) {
		t.Fatalf("%d %s %q", answer.Code, answer.Body, got)
	}
}
