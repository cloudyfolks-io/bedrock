package operator

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

func serviceAccount(namespace, name string, spec iamv1.ServiceAccountSpec) *iamv1.ServiceAccount {
	return &iamv1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Spec: spec}
}

func TestServiceAccountAdmission(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	for _, namespace := range []*corev1.Namespace{
		{ObjectMeta: metav1.ObjectMeta{Name: "bedrock-system"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "acme-web", Labels: map[string]string{commonv1.LabelProject: "web"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "plain"}},
	} {
		createValid(t, c, namespace)
	}
	applyManifest(t, ctx, c, filepath.Join("..", "..", "manifests", "85-authn", "25-serviceaccount-policy.yaml"))
	waitForRefusal(t, c, func(i int) client.Object {
		return serviceAccount("plain", fmt.Sprintf("probe-%d", i), iamv1.ServiceAccountSpec{})
	})

	project := serviceAccount("acme-web", "ci", iamv1.ServiceAccountSpec{Role: "viewer", Secrets: []iamv1.ServiceAccountSecret{{SHA256: strings.Repeat("a", 64)}}})
	createValid(t, c, project)
	system := serviceAccount("bedrock-system", "cloud", iamv1.ServiceAccountSpec{Groups: []string{iamv1.GroupAdmins}})
	createValid(t, c, system)

	createInvalid(t, c, serviceAccount("plain", "a", iamv1.ServiceAccountSpec{Role: "viewer"}), "a project namespace or bedrock-system")
	createInvalid(t, c, serviceAccount("acme-web", "a", iamv1.ServiceAccountSpec{}), "needs a role")
	createInvalid(t, c, serviceAccount("acme-web", "a", iamv1.ServiceAccountSpec{Role: "viewer", Groups: []string{iamv1.GroupAdmins}}), "has no groups")
	createInvalid(t, c, serviceAccount("bedrock-system", "a", iamv1.ServiceAccountSpec{Role: "viewer"}), "has no role")
	createInvalid(t, c, serviceAccount("bedrock-system", "a", iamv1.ServiceAccountSpec{Groups: []string{"scope:acme-web:owner"}}), "does not start with scope:")
	createInvalid(t, c, serviceAccount("acme-web", "a", iamv1.ServiceAccountSpec{Role: "viewer:x"}), "spec.role")
	createInvalid(t, c, serviceAccount("acme-web", "a", iamv1.ServiceAccountSpec{Role: "viewer", Secrets: []iamv1.ServiceAccountSecret{{SHA256: "brs_plain"}}}), "spec.secrets[0].sha256")
	hash := iamv1.ServiceAccountSecret{SHA256: strings.Repeat("b", 64)}
	createInvalid(t, c, serviceAccount("acme-web", "a", iamv1.ServiceAccountSpec{Role: "viewer", Secrets: []iamv1.ServiceAccountSecret{hash, hash, hash}}), "spec.secrets")

	project.Spec.Groups = []string{iamv1.GroupAdmins}
	updateInvalid(t, c, project, "has no groups")
}

func waitForRefusal(t *testing.T, c client.Client, probe func(int) client.Object) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for i := 0; time.Now().Before(deadline); i++ {
		obj := probe(i)
		if c.Create(context.Background(), obj) != nil {
			return
		}
		_ = c.Delete(context.Background(), obj)
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("the policy was never enforced by the API server")
}
