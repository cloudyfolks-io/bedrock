//go:build e2e

package authn

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/account"
	"github.com/cloudyfolks-io/bedrock/internal/authn/secret"
	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
)

const (
	grantTenant = "granttoken"
	grantUser   = "grant-token-user"
)

func testTokenGrants(t *testing.T, e env) {
	ctx := context.Background()
	user := newUser(grantUser, nil)
	tenant := &iamv1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: grantTenant},
		Spec:       iamv1.TenantSpec{Network: iamv1.TenantNetworkSpec{VPCCIDR: "10.112.0.0/16"}},
	}
	// The user may write in both projects, so only the grant limits the token.
	project := func(name string) *iamv1.Project {
		return &iamv1.Project{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: iamv1.ProjectSpec{
			TenantRef: grantTenant,
			Members:   []iamv1.ProjectMember{{Ref: iamv1.SubjectRef{Kind: iamv1.SubjectKindUser, Name: user.Name}, Role: iamv1.MemberRoleEditor}},
		}}
	}
	granted, other := project("granted"), project("notgranted")
	token, err := secret.NewAPIToken(rand.Reader)
	if err != nil {
		t.Fatalf("new api token: %v", err)
	}
	create := func(objects ...client.Object) {
		t.Helper()
		for _, object := range objects {
			if err := e.k8s.Create(ctx, object); err != nil {
				t.Fatalf("create %s: %v", object.GetName(), err)
			}
		}
	}
	create(&user, tenant, granted, other)
	apiToken := account.NewToken(user.Name, "e2e-grants", []iamv1.TokenGrant{{Project: granted.Name, ProjectUID: granted.UID, Role: iamv1.MemberRoleViewer}}, nil, token)
	create(&apiToken)
	t.Cleanup(func() {
		for _, object := range []client.Object{granted, other, tenant, &apiToken, &user} {
			if err := client.IgnoreNotFound(e.k8s.Delete(context.Background(), object)); err != nil {
				t.Errorf("delete %s: %v", object.GetName(), err)
			}
		}
	})

	namespace, otherNamespace := grantTenant+"-"+granted.Name, grantTenant+"-"+other.Name
	list := func(namespace string) commandResult {
		return runCommand("kubectl", os.Environ(), tokenArgs(e.api, token, "get", "virtualmachines.compute.cloudyfolks.io", "-n", namespace)...)
	}
	// The operator binds the role of the grant.
	for deadline := time.Now().Add(5 * time.Minute); ; time.Sleep(3 * time.Second) {
		result := list(namespace)
		if result.err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the token never lists the VMs of %s: %v: %s", namespace, result.err, result.stderr)
		}
	}
	username := "bedrock:token:" + string(apiToken.UID)
	if got := kubectlWhoami(t, e.api, token).Status.UserInfo.Username; got != username {
		t.Fatalf("whoami username = %q, want %s", got, username)
	}
	if result := list(otherNamespace); result.err == nil || !strings.Contains(result.stderr, "Forbidden") {
		t.Fatalf("the token in the project without a grant: %v: %s", result.err, result.stderr)
	}
	if kubectlCanI(t, e.api, token, "create", "virtualmachines.compute.cloudyfolks.io", namespace) {
		t.Fatal("a viewer token may create VMs")
	}

	// The audit log names the token and its user on the same request.
	log := filepath.Join(hostpaths.AuditLogDir, "audit.log")
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(3 * time.Second) {
		raw, err := os.ReadFile(log)
		if err != nil {
			t.Fatalf("read the audit log: %v", err)
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.Contains(line, `"username":"`+username+`"`) && strings.Contains(line, `"`+iamv1.ExtraTokenUser+`":["bedrock:`+user.Name+`"]`) {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no line in %s names both %s and the user %s", log, username, user.Name)
		}
	}
}
