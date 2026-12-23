package proxy

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

// The token of the account bedrock:sa:forward-web:runner in tokenFileContent. It
// names the secret with the hash of 64 a.
const runnerToken = "jwt.eyJiZWRyb2NrX3NlY3JldCI6ImFhYWFhYWFhYWFhYWFhYWEifQ.runner"

func TestAnOpenPortForwardEndsWithItsServiceAccount(t *testing.T) {
	startEnv(t)
	privileged := proxyRights(t)
	upstream, err := NewUpstream(testCfg)
	if err != nil {
		t.Fatal(err)
	}
	checkAccessEvery(t, 50*time.Millisecond)
	createIfMissing(t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "forward-web"}})

	secretOf := func(letter string) iamv1.ServiceAccountSecret {
		return iamv1.ServiceAccountSecret{SHA256: strings.Repeat(letter, 64)}
	}
	runner := func() *iamv1.ServiceAccount {
		return &iamv1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{Name: "runner", Namespace: "forward-web"},
			Spec:       iamv1.ServiceAccountSpec{Role: "viewer", Secrets: []iamv1.ServiceAccountSecret{secretOf("a")}},
		}
	}
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "forward-sa", Namespace: "forward-web"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{"compute.cloudyfolks.io"}, Resources: []string{"virtualmachines/portforward"}, Verbs: []string{"get"}}},
	}
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "forward-sa", Namespace: "forward-web"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "forward-sa"},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "Group", Name: iamv1.ScopeGroup("forward-web", "viewer")}},
	}
	createIfMissing(t, role, binding)

	// open starts from a fresh account, and waits for the binding.
	open := func() (chan struct{}, func()) {
		t.Helper()
		_ = testClient.Delete(context.Background(), runner())
		createIfMissing(t, runner())
		check := accessLeft(privileged, runnerToken, User{Name: "bedrock:sa:forward-web:runner"}, subresourceAttributes(subresourceTarget{plural: "virtualmachines", subresource: "portforward", key: client.ObjectKey{Namespace: "forward-web", Name: "vm1"}}, http.MethodGet))
		deadline := time.Now().Add(30 * time.Second)
		for {
			allowed, err := check(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if allowed {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the account never gets the right")
			}
			time.Sleep(100 * time.Millisecond)
		}
		ended, stop := openForward(t, upstream, privileged, runnerToken)
		staysOpen(t, ended)
		return ended, stop
	}
	update := func(change func(*iamv1.ServiceAccount)) {
		t.Helper()
		stored := runner()
		if err := testClient.Get(context.Background(), client.ObjectKeyFromObject(stored), stored); err != nil {
			t.Fatal(err)
		}
		change(stored)
		if err := testClient.Update(context.Background(), stored); err != nil {
			t.Fatal(err)
		}
	}

	for name, revoke := range map[string]func(){
		"disabled": func() { update(func(a *iamv1.ServiceAccount) { a.Spec.Disabled = true }) },
		"deleted": func() {
			if err := testClient.Delete(context.Background(), runner()); err != nil {
				t.Fatal(err)
			}
		},
		"secret expired": func() {
			past := metav1.NewTime(time.Now().Add(-time.Minute))
			update(func(a *iamv1.ServiceAccount) { a.Spec.Secrets[0].ExpiresAt = &past })
		},
		"role changed": func() { update(func(a *iamv1.ServiceAccount) { a.Spec.Role = "editor" }) },
	} {
		t.Run(name, func(t *testing.T) {
			ended, stop := open()
			defer stop()
			revoke()
			endsSoon(t, ended)
		})
	}

	t.Run("secret rotated", func(t *testing.T) {
		ended, stop := open()
		defer stop()
		update(func(a *iamv1.ServiceAccount) { a.Spec.Secrets = append(a.Spec.Secrets, secretOf("b")) })
		staysOpen(t, ended)
		update(func(a *iamv1.ServiceAccount) { a.Spec.Secrets = a.Spec.Secrets[1:] })
		endsSoon(t, ended)
	})
}
