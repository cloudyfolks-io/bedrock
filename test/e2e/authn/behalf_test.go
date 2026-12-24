//go:build e2e

package authn

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	auditv1 "k8s.io/apiserver/pkg/apis/audit/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const (
	behalfTenant   = "behalf"
	behalfAccount  = "cloud"
	behalfCustomer = "cust-7"
	behalfObject   = "behalf-marker"
)

// testOnBehalfOf has one service account create and delete an object and stop a
// VM through the proxy for a customer. The audit log names both for each.
func testOnBehalfOf(t *testing.T, e env) {
	ctx := context.Background()
	password := "brs_" + randomToken(36)
	hash := sha256.Sum256([]byte(password))
	account := &iamv1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Namespace: release.SystemNamespace, Name: behalfAccount},
		Spec:       iamv1.ServiceAccountSpec{Groups: []string{iamv1.GroupAdmins}, Secrets: []iamv1.ServiceAccountSecret{{SHA256: hex.EncodeToString(hash[:])}}},
	}
	tenant := &iamv1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: behalfTenant}, Spec: iamv1.TenantSpec{Network: iamv1.TenantNetworkSpec{VPCCIDR: "10.114.0.0/16"}}}
	project := &iamv1.Project{ObjectMeta: metav1.ObjectMeta{Name: "shop"}, Spec: iamv1.ProjectSpec{TenantRef: behalfTenant}}
	namespace := behalfTenant + "-shop"
	// The root volume does not exist, so no pod starts.
	vm := &computev1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "behalf-vm"},
		Spec:       computev1.VirtualMachineSpec{Compute: &computev1.VMCompute{Cores: 1, MemoryMiB: 128}, RootDisk: computev1.VMRootDisk{VolumeRef: "absent"}, Running: true},
	}
	t.Cleanup(func() {
		for _, object := range []client.Object{vm, project, tenant, account} {
			if err := client.IgnoreNotFound(e.k8s.Delete(context.Background(), object)); err != nil {
				t.Errorf("delete %s: %v", object.GetName(), err)
			}
		}
	})
	for _, object := range []client.Object{account, tenant, project} {
		if err := e.k8s.Create(ctx, object); err != nil {
			t.Fatalf("create %s: %v", object.GetName(), err)
		}
	}
	eventually(t, "the namespace of the project", func() bool {
		return e.k8s.Get(ctx, client.ObjectKey{Name: namespace}, &corev1.Namespace{}) == nil
	})
	if err := e.k8s.Create(ctx, vm); err != nil {
		t.Fatalf("create the VM: %v", err)
	}

	token := tokensFrom(t, e, tokenRequest(t, e, url.Values{
		"grant_type":    {iamv1.GrantClientCredentials},
		"client_id":     {release.SystemNamespace + "/" + behalfAccount},
		"client_secret": {password},
	})).AccessToken
	actor := iamv1.AuthnPrefix + iamv1.SubjectServiceAccount + release.SystemNamespace + ":" + behalfAccount
	forCustomer := func(args ...string) {
		t.Helper()
		kubectlDo(t, tokenArgs(e.api, token, append([]string{
			"--as=" + actor, "--as-group=" + iamv1.AuthnPrefix + iamv1.GroupAdmins, "--as-user-extra=" + iamv1.ExtraOnBehalfOf + "=" + behalfCustomer,
		}, args...)...)...)
	}
	forCustomer("-n", namespace, "create", "configmap", behalfObject)
	forCustomer("-n", namespace, "delete", "configmap", behalfObject)
	forCustomer("create", "--raw", "/apis/compute.cloudyfolks.io/v1alpha1/namespaces/"+namespace+"/virtualmachines/"+vm.Name+"/stop", "-f", os.DevNull)

	named := func(event auditv1.Event) bool {
		return event.ImpersonatedUser != nil && slices.Equal(event.ImpersonatedUser.Extra[iamv1.ExtraOnBehalfOf], []string{behalfCustomer}) && event.User.Username == actor
	}
	proxied := "bedrock-proxy actor=" + actor + " on-behalf-of=" + behalfCustomer
	wanted := map[string]func(auditv1.Event) bool{
		"the create": func(event auditv1.Event) bool {
			return event.Verb == "create" && event.ObjectRef.Resource == "configmaps" && event.ObjectRef.Name == behalfObject && named(event)
		},
		"the delete": func(event auditv1.Event) bool {
			return event.Verb == "delete" && event.ObjectRef.Resource == "configmaps" && event.ObjectRef.Name == behalfObject && named(event)
		},
		"the stop": func(event auditv1.Event) bool {
			return event.Verb == "patch" && event.ObjectRef.Resource == "virtualmachines" && event.ObjectRef.Name == vm.Name &&
				strings.HasPrefix(event.User.Username, "system:serviceaccount:"+release.SystemNamespace+":") && event.UserAgent == proxied
		},
	}
	log := filepath.Join(hostpaths.AuditLogDir, "audit.log")
	defer func() {
		for what := range wanted {
			t.Logf("not in the audit log: %s", what)
		}
	}()
	eventually(t, "the create, the delete and the stop in the audit log", func() bool {
		raw, err := os.ReadFile(log)
		if err != nil {
			t.Fatalf("read the audit log: %v", err)
		}
		for _, line := range strings.Split(string(raw), "\n") {
			var event auditv1.Event
			if json.Unmarshal([]byte(line), &event) != nil || event.ObjectRef == nil || event.ObjectRef.Namespace != namespace {
				continue
			}
			for what, match := range wanted {
				if match(event) {
					delete(wanted, what)
				}
			}
		}
		return len(wanted) == 0
	})
}
