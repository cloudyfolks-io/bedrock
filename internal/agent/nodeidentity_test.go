package agent

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/hostruntime"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const identityNode = "identity-node"

type forbiddenRecorder struct {
	next http.RoundTripper
	t    *testing.T
}

func (r forbiddenRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.next.RoundTrip(req)
	if err == nil && resp.StatusCode == http.StatusForbidden {
		r.t.Errorf("node identity is forbidden: %s %s", req.Method, req.URL.Path)
	}
	return resp, err
}

func applyShippedAgentRBAC(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	system := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}}
	if err := k8sClient.Create(ctx, system); client.IgnoreAlreadyExists(err) != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join("..", "..", "manifests", "90-bedrock", "agent*-rbac.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("agent rbac manifests: %v %v", files, err)
	}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, doc := range strings.Split(string(raw), "\n---\n") {
			object := &unstructured.Unstructured{}
			if err := yaml.Unmarshal([]byte(doc), &object.Object); err != nil {
				t.Fatal(err)
			}
			if err := k8sClient.Create(ctx, object); client.IgnoreAlreadyExists(err) != nil {
				t.Fatalf("%s: %v", file, err)
			}
		}
	}
}

func grantNodeAuthorizerEquivalent(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	role := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRole",
		"metadata": map[string]any{"name": "test-node-authorizer"},
		"rules":    []any{map[string]any{"apiGroups": []any{""}, "resources": []any{"nodes"}, "verbs": []any{"get", "list", "watch"}}},
	}}
	binding := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRoleBinding",
		"metadata": map[string]any{"name": "test-node-authorizer"},
		"roleRef":  map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": "test-node-authorizer"},
		"subjects": []any{map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "User", "name": "system:node:" + identityNode}},
	}}
	for _, object := range []client.Object{role, binding} {
		if err := k8sClient.Create(ctx, object); client.IgnoreAlreadyExists(err) != nil {
			t.Fatal(err)
		}
	}
}

func nodeIdentityConfig(t *testing.T) *rest.Config {
	t.Helper()
	conf := rest.CopyConfig(cfg)
	conf.Impersonate = rest.ImpersonationConfig{UserName: "system:node:" + identityNode, Groups: []string{"system:nodes", "system:authenticated"}}
	conf.Wrap(func(next http.RoundTripper) http.RoundTripper { return forbiddenRecorder{next: next, t: t} })
	return conf
}

func nodeIdentityRESTClient(t *testing.T) client.Client {
	t.Helper()
	c, err := client.New(nodeIdentityConfig(t), client.Options{Scheme: k8sClient.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAgentCallsStayWithinTheRightsOfTheNodeIdentity(t *testing.T) {
	ctx := context.Background()
	applyShippedAgentRBAC(t)
	grantNodeAuthorizerEquivalent(t)
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: identityNode}}
	if err := k8sClient.Create(ctx, node); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, node) })
	nodeClient := nodeIdentityRESTClient(t)

	createControlPlaneHost(t, identityNode, platformv1.RoleControlPlane)
	own := getHost(t, identityNode)
	own.Spec.Management.Enabled = true
	if err := k8sClient.Update(ctx, &own); err != nil {
		t.Fatal(err)
	}
	createCluster(t, platformv1.ClusterSpec{})

	deps := newDeps(&host.FakeExec{}, time.Now())
	deps.Node = identityNode
	deps.Root = t.TempDir()
	deps.Apply = func(context.Context, hostruntime.Deps, hostruntime.Config) []platformv1.StepResult { return nil }
	deps.Guard = func(context.Context, hostruntime.Deps, hostruntime.Config) error { return nil }

	t.Run("Tick reads own Host and the Cluster and writes the Host status", func(t *testing.T) {
		if err := Tick(ctx, nodeClient, deps); err != nil {
			t.Fatal(err)
		}
		if cond := requireCondition(t, identityNode, platformv1.ConditionManagementApplied); cond.Status != metav1.ConditionTrue {
			t.Fatalf("condition %+v", cond)
		}
	})
	t.Run("own Host and the Cluster are watched", func(t *testing.T) {
		watching, err := client.NewWithWatch(nodeIdentityConfig(t), client.Options{Scheme: k8sClient.Scheme()})
		if err != nil {
			t.Fatal(err)
		}
		_, stop, err := watchOwn(ctx, watching, identityNode)
		if err != nil {
			t.Fatal(err)
		}
		stop()
	})
	t.Run("backup schedule and archive recipients are read", func(t *testing.T) {
		if _, err := etcdSchedule(ctx, nodeClient); err != nil {
			t.Fatal(err)
		}
		if _, err := archiveRecipientsValue(ctx, nodeClient); err != nil {
			t.Fatal(err)
		}
		if err := tidyBackupDir(ctx, nodeClient, deps); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("authn and encryption steps read own Host", func(t *testing.T) {
		if err := EnableAuthnArgs(ctx, nodeClient, deps); err != nil {
			t.Fatal(err)
		}
		if err := ApplyEncryption(ctx, nodeClient, deps, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("defrag lists Hosts", func(t *testing.T) {
		if err := RunEtcdDefrag(ctx, nodeClient, deps); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("etcd ship reads backup.target and the agent credentials Secret", func(t *testing.T) {
		shipDeps := shipSetup(t, newShipBucket(t), true)
		shipDeps.Node = identityNode
		writeLocalSnapshots(t, shipDeps, "etcd-20261008T020000Z"+sealedSuffix)
		if err := RunEtcdShip(ctx, nodeClient, shipDeps); err != nil {
			t.Fatal(err)
		}
	})
}
