package addons

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

func testHost(role string, kvm *bool, reported bool) platformv1.Host {
	host := platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "h"}, Spec: platformv1.HostSpec{Roles: []string{role}}}
	if reported {
		host.Status.Checks = &platformv1.HostChecks{KVM: kvm}
	}
	return host
}

func TestKataPreflight(t *testing.T) {
	yes, no := true, false
	workload := platformv1.RoleWorkload
	cases := []struct {
		name  string
		hosts []platformv1.Host
		want  VerdictState
	}{
		{"no hosts", nil, VerdictUnknown},
		{"kvm host", []platformv1.Host{testHost(workload, &yes, true)}, VerdictPassed},
		{"no kvm host", []platformv1.Host{testHost(workload, &no, true)}, VerdictFailed},
		{"nil checks", []platformv1.Host{testHost(workload, nil, false)}, VerdictUnknown},
		{"nil fact", []platformv1.Host{testHost(workload, nil, true)}, VerdictUnknown},
		{"true and nil", []platformv1.Host{testHost(workload, nil, false), testHost(workload, &yes, true)}, VerdictPassed},
		{"false and nil", []platformv1.Host{testHost(workload, &no, true), testHost(workload, nil, false)}, VerdictUnknown},
		{"control plane only", []platformv1.Host{testHost(platformv1.RoleControlPlane, &yes, true)}, VerdictFailed},
	}
	for _, c := range cases {
		got := KataPreflight(c.hosts)
		if got.State != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got.State, c.want)
		}
	}
	if got := KataPreflight([]platformv1.Host{testHost(workload, &no, true)}); got.Reason != "NoKVM" {
		t.Errorf("reason %q", got.Reason)
	}
	if got := KataPreflight(nil); got.Reason != "WaitingForHosts" {
		t.Errorf("reason %q", got.Reason)
	}
}
