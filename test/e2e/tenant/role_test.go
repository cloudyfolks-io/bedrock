//go:build e2e

package tenant

import (
	"context"
	"net/http"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const bindingTimeout = 2 * time.Minute

// requireCustomRole gives the stranger a role that only starts and stops VMs,
// checks what the member can do and takes the role away again.
func requireCustomRole(t *testing.T, e env, token string) {
	t.Helper()
	ctx := context.Background()
	namespace := objectOf(corev1.SchemeGroupVersion.WithKind("Namespace"))
	if err := e.k8s.Get(ctx, client.ObjectKey{Name: e.namespace}, namespace); err != nil {
		t.Fatal(err)
	}
	tenant := namespace.GetLabels()["bedrock.cloudyfolks.io/tenant"]
	projectName := namespace.GetLabels()["bedrock.cloudyfolks.io/project"]

	iam := schema.GroupVersion{Group: "iam.cloudyfolks.io", Version: "v1alpha1"}
	role := objectOf(iam.WithKind("Role"))
	role.SetName(tenant + "-operator")
	role.Object["spec"] = map[string]any{"tenantRef": tenant, "rules": []any{
		map[string]any{"apiGroups": []any{"compute.cloudyfolks.io"}, "resources": []any{"virtualmachines"}, "verbs": []any{"get", "list", "watch"}},
		map[string]any{"apiGroups": []any{"compute.cloudyfolks.io"}, "resources": []any{"virtualmachines/start", "virtualmachines/stop"}, "verbs": []any{"update"}},
	}}
	if err := e.k8s.Create(ctx, role); err != nil {
		t.Fatalf("create the role: %v", err)
	}
	project := objectOf(iam.WithKind("Project"))
	if err := e.k8s.Get(ctx, client.ObjectKey{Name: projectName}, project); err != nil {
		t.Fatal(err)
	}
	before, _, _ := unstructured.NestedSlice(project.Object, "spec", "members")
	member := map[string]any{"ref": map[string]any{"kind": rbacv1.UserKind, "name": "erin"}, "role": role.GetName()}
	setMembers(t, e, project, append(append([]any{}, before...), member))
	t.Cleanup(func() {
		setMembers(t, e, project, before)
		if err := e.k8s.Delete(ctx, role); err != nil {
			t.Errorf("delete the role: %v", err)
		}
		waitFor(t, bindingTimeout, "the member loses the role", func() (bool, string) {
			status, body := e.bearer(t, token, http.MethodGet, e.apiURL(e.vmPath("")))
			return status == http.StatusForbidden, printable(body)
		})
	})

	waitFor(t, bindingTimeout, "the member stops the VM", func() (bool, string) {
		status, body := e.post(t, token, "stop")
		return status == http.StatusAccepted, printable(body)
	})
	e.waitVMPhase(t, "Stopped", stopTimeout)
	status, body := e.post(t, token, "start")
	requireStatus(t, "custom role start", status, http.StatusAccepted, body)
	e.waitVMPhase(t, "Running", startTimeout)
	status, body = e.bearer(t, token, http.MethodDelete, e.apiURL(e.vmPath("")))
	requireStatus(t, "custom role delete", status, http.StatusForbidden, body)
}

func setMembers(t *testing.T, e env, project *unstructured.Unstructured, members []any) {
	t.Helper()
	waitFor(t, bindingTimeout, "the members of the project", func() (bool, string) {
		if err := e.k8s.Get(context.Background(), client.ObjectKeyFromObject(project), project); err != nil {
			return false, err.Error()
		}
		if err := unstructured.SetNestedSlice(project.Object, members, "spec", "members"); err != nil {
			return false, err.Error()
		}
		err := e.k8s.Update(context.Background(), project)
		if err != nil {
			return false, err.Error()
		}
		return true, ""
	})
}
