package operator

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

func cdiInfraOf(t *testing.T, hosts []platformv1.Host) map[string]any {
	t.Helper()
	out, err := RenderVirtualization(AddonInput{Settings: map[string]string{"virt.emulation": "false"}, Hosts: hosts})
	if err != nil {
		t.Fatal(err)
	}
	cdi := findObject(out.Objects, "CDI", "cdi")
	infra, found, _ := unstructured.NestedMap(cdi.Object, "spec", "infra")
	if !found {
		t.Fatalf("cdi spec %+v", cdi.Object["spec"])
	}
	return infra
}

func TestCDIInfraScalesWithTheControllers(t *testing.T) {
	single := cdiInfraOf(t, []platformv1.Host{hostWithRoles("n1", platformv1.RoleControlPlane), hostWithRoles("w1", platformv1.RoleWorkload), hostWithRoles("w2", platformv1.RoleWorkload)})
	three := cdiInfraOf(t, []platformv1.Host{hostWithRoles("n1", platformv1.RoleControlPlane), hostWithRoles("n2", platformv1.RoleControlPlane), hostWithRoles("n3", platformv1.RoleControlPlane)})
	for _, field := range []string{"apiServerReplicas", "deploymentReplicas", "uploadProxyReplicas"} {
		if single[field] != int64(1) {
			t.Errorf("one controller: %s = %v, want 1 (set, so a shrink removes the second replica)", field, single[field])
		}
		if three[field] != int64(2) {
			t.Errorf("three controllers: %s = %v, want 2", field, three[field])
		}
	}
	if selector, _, _ := unstructured.NestedString(three, "nodeSelector", "kubernetes.io/os"); selector != "linux" {
		t.Errorf("infra node selector %v", three["nodeSelector"])
	}
	if _, found := three["affinity"]; found {
		t.Fatal("CDI adds a preferred anti-affinity for the replicas of each Deployment itself; Bedrock sets none")
	}
}
