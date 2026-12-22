//go:build e2e

package authn

import (
	"context"
	"crypto/rand"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/account"
	"github.com/cloudyfolks-io/bedrock/internal/authn/secret"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const (
	leaverUser       = "ldap-e2e-leaver"
	leaverPassword   = "ldap-e2e-leaver-pw"
	upstreamDeadline = 3 * time.Minute
	ldapBase         = "ou=people,dc=bedrock,dc=test"
)

func kubectlDo(t *testing.T, args ...string) string {
	t.Helper()
	result := runCommand("kubectl", os.Environ(), args...)
	if result.err != nil {
		t.Fatalf("kubectl %v: %v: %s", args, result.err, result.stderr)
	}
	return result.stdout
}

func ldapCommand(command ...string) []string {
	return append([]string{"-n", "authn-e2e", "exec", "deploy/openldap", "--", "env", "LDAPTLS_CACERT=/container/service/slapd/assets/certs/ca.crt"}, command...)
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(upstreamDeadline)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %s", what, upstreamDeadline)
		}
		time.Sleep(3 * time.Second)
	}
}

// restartAuthn makes a new replica lead, which checks every provider at once
// instead of after the next interval.
func restartAuthn(t *testing.T) {
	t.Helper()
	kubectlDo(t, "-n", release.SystemNamespace, "delete", "pod", "-l", "app=bedrock-authn", "--wait=true")
	kubectlDo(t, "-n", release.SystemNamespace, "rollout", "status", "deployment/bedrock-authn", "--timeout=180s")
}

func upstreamCondition(t *testing.T, e env, name string) (string, string) {
	t.Helper()
	var user iamv1.User
	if err := e.k8s.Get(context.Background(), client.ObjectKey{Namespace: release.SystemNamespace, Name: name}, &user); err != nil {
		t.Fatalf("read the user %s: %v", name, err)
	}
	condition := meta.FindStatusCondition(user.Status.Conditions, iamv1.ConditionUpstreamActive)
	if condition == nil {
		return "", ""
	}
	return string(condition.Status), condition.Reason
}

func testDexGrantRotation(t *testing.T, e env) {
	t.Helper()
	name := iamv1.UserObjectName("carol@example.test")
	grant := func() string {
		var stored corev1.Secret
		if err := e.k8s.Get(context.Background(), client.ObjectKey{Namespace: release.SystemNamespace, Name: name + "-upstream"}, &stored); err != nil {
			t.Fatalf("read the stored grant of carol: %v", err)
		}
		return string(stored.Data["refreshToken"])
	}
	before := grant()
	if before == "" {
		t.Fatal("carol: the sign-in through Dex stored no refresh token")
	}
	restartAuthn(t)
	eventually(t, "carol: the check rotates the Dex refresh token", func() bool { return grant() != before })
	if status, reason := upstreamCondition(t, e, name); status != "True" {
		t.Fatalf("carol: UpstreamActive is %s %s, want True", status, reason)
	}
}

func refreshStatus(t *testing.T, e env, refreshToken string) (int, []byte) {
	t.Helper()
	return sendToken(t, e, tokenRequest(t, e, refreshForm(clientCLI, refreshToken)))
}

func testLDAPLeaver(t *testing.T, e env) {
	t.Helper()
	ctx := context.Background()
	name := iamv1.UserObjectName(leaverUser)
	c := newLoginClient(t, e)
	verifier := randomToken(32)
	ch := c.startAuthorize(t, clientCLI, verifier, offlineScopes)
	ch = c.username(t, ch, leaverUser)
	ch = c.password(t, ch, leaverPassword)
	requireChallenge(t, "leaver: after password", ch, "done")
	tokens := tokensFrom(t, e, tokenRequest(t, e, codeForm(clientCLI, verifier, c.finishLogin(t, ch))))
	apiToken, err := secret.NewAPIToken(rand.Reader)
	if err != nil {
		t.Fatalf("new api token: %v", err)
	}
	object := account.NewToken(name, "e2e-authn", nil, nil, apiToken)
	if err := e.k8s.Create(ctx, &object); err != nil {
		t.Fatalf("create api token: %v", err)
	}
	kubectlWhoami(t, e.api, apiToken)

	kubectlDo(t, "-n", "authn-e2e", "scale", "deployment/openldap", "--replicas=0")
	kubectlDo(t, "-n", "authn-e2e", "wait", "--for=delete", "pod", "-l", "app=openldap", "--timeout=180s")
	restartAuthn(t)
	eventually(t, "leaver: the check finds the directory unreachable", func() bool {
		logs := kubectlDo(t, "-n", release.SystemNamespace, "logs", "-l", "app=bedrock-authn", "--tail=-1")
		return strings.Contains(logs, "upstream check failed") && strings.Contains(logs, leaverUser)
	})
	if status, reason := upstreamCondition(t, e, name); status != "True" {
		t.Fatalf("leaver: an unreachable directory gave UpstreamActive %s %s", status, reason)
	}
	status, body := refreshStatus(t, e, tokens.RefreshToken)
	if status != http.StatusOK {
		t.Fatalf("leaver: refresh while the directory is down: status %d: %s", status, body)
	}
	kubectlWhoami(t, e.api, apiToken)
	refreshed := decodeTokens(t, body)

	kubectlDo(t, "-n", "authn-e2e", "scale", "deployment/openldap", "--replicas=1")
	kubectlDo(t, "-n", "authn-e2e", "rollout", "status", "deployment/openldap", "--timeout=180s")
	entry := "uid=" + leaverUser + "," + ldapBase
	eventually(t, "leaver: the directory answers again", func() bool {
		result := runCommand("kubectl", os.Environ(), ldapCommand("ldapsearch", "-x", "-H", "ldaps://openldap.authn-e2e.svc:636",
			"-D", "cn=reader,dc=bedrock,dc=test", "-w", "reader-e2e-pw", "-b", ldapBase, "(uid="+leaverUser+")", "-o", "ldif-wrap=no")...)
		return result.err == nil && strings.Contains(result.stdout, "dn: "+entry)
	})
	kubectlDo(t, ldapCommand("ldapdelete", "-x", "-H", "ldaps://openldap.authn-e2e.svc:636",
		"-D", "cn=admin,dc=bedrock,dc=test", "-w", "openldap-admin-e2e-pw", entry)...)
	restartAuthn(t)
	eventually(t, "leaver: the check does not find the user", func() bool {
		_, reason := upstreamCondition(t, e, name)
		return reason == iamv1.ReasonNotFoundAtProvider
	})
	if status, body := refreshStatus(t, e, refreshed.RefreshToken); status < 400 || status >= 500 {
		t.Fatalf("leaver: refresh after the deletion: status %d: %s", status, body)
	}
	eventually(t, "leaver: the API token is refused", func() bool {
		refused, _ := kubectlRefused(e.api, apiToken)
		return refused
	})
}
