package operator

import (
	"crypto/rand"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/encryption"
)

var rotationNow = time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)

type configChain struct {
	one, added, promoted, removed []byte
}

func newConfigChain(t *testing.T) configChain {
	t.Helper()
	one, err := encryption.NewConfig(rand.Reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	added, err := encryption.AddKey(one, "key2", rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	promoted, err := encryption.Promote(added, "key2")
	if err != nil {
		t.Fatal(err)
	}
	removed, err := encryption.RemoveKey(promoted, "key1")
	if err != nil {
		t.Fatal(err)
	}
	return configChain{one: one, added: added, promoted: promoted, removed: removed}
}

func decideRotation(in rotationInput) rotationDecision {
	count := int32(len(controlPlaneHosts(in.Hosts)))
	reported := metav1.NewTime(in.Now)
	hosts := make([]platformv1.Host, len(in.Hosts))
	for index, host := range in.Hosts {
		hosts[index] = *host.DeepCopy()
		if hosts[index].Status.ReportedAt == nil {
			hosts[index].Status.ReportedAt = &reported
		}
		if checks := hosts[index].Status.Checks; checks != nil && checks.EtcdMembers == 0 {
			checks.EtcdMembers = count
		}
	}
	in.Hosts = hosts
	present := map[string]bool{}
	for _, node := range in.Nodes {
		present[node.Name] = true
	}
	leased := map[string]bool{}
	for _, lease := range in.Leases {
		leased[lease.Name] = true
	}
	for _, host := range hosts {
		if !present[host.Name] {
			in.Nodes = append(in.Nodes, heartbeatNode(host.Name, 0))
		}
		if !leased[host.Name] {
			in.Leases = append(in.Leases, leaseOf(host.Name, 0))
		}
	}
	return nextRotation(in)
}

func controlPlaneHost(name, hash string) platformv1.Host {
	return platformv1.Host{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       platformv1.HostSpec{Roles: []string{platformv1.RoleControlPlane}},
		Status: platformv1.HostStatus{
			Checks:     &platformv1.HostChecks{EtcdHealthy: true},
			Encryption: &platformv1.EncryptionFileStatus{Hash: hash},
		},
	}
}

func withGrant(host platformv1.Host, hash string) platformv1.Host {
	host.Annotations = map[string]string{platformv1.AnnotationEncryptionApply: hash}
	return host
}

func phaseStatus(phase string) platformv1.EncryptionRotationStatus {
	return platformv1.EncryptionRotationStatus{Phase: phase, OldKey: "key1", NewKey: "key2"}
}

func keysOf(t *testing.T, content []byte) []string {
	t.Helper()
	names, err := encryption.Keys(content)
	if err != nil {
		t.Fatal(err)
	}
	return names
}

func TestRotationStartsOnRotate(t *testing.T) {
	chain := newConfigChain(t)
	got := decideRotation(rotationInput{Action: platformv1.EncryptionActionRotate, Secret: chain.one, Hosts: []platformv1.Host{controlPlaneHost("a", encryption.Hash(chain.one))}, Now: rotationNow, Random: rand.Reader})
	if got.Status.Phase != platformv1.RotationAddingKey || got.Status.OldKey != "key1" || got.Status.NewKey != "key2" {
		t.Fatalf("status %+v", got.Status)
	}
	if !got.ClearAction || got.Grant != "" {
		t.Fatalf("decision %+v", got)
	}
	if !slices.Equal(keysOf(t, got.Secret), []string{"key1", "key2"}) {
		t.Fatalf("secret keys %v", keysOf(t, got.Secret))
	}
}

func TestRotationRefusals(t *testing.T) {
	chain := newConfigChain(t)
	cases := []struct {
		name    string
		in      rotationInput
		message string
	}{
		{"kms", rotationInput{Action: platformv1.EncryptionActionRotate, KMS: true, Secret: chain.one}, "KMS"},
		{"release being applied", rotationInput{Action: platformv1.EncryptionActionRotate, Applying: true, Secret: chain.one}, "release is being applied"},
		{"no secret", rotationInput{Action: platformv1.EncryptionActionRotate}, "not encrypted"},
		{"in progress", rotationInput{Action: platformv1.EncryptionActionRotate, Secret: chain.added, Status: phaseStatus(platformv1.RotationAddingKey)}, "in progress"},
		{"two keys already", rotationInput{Action: platformv1.EncryptionActionRotate, Secret: chain.added}, "unfinished"},
		{"revert while idle", rotationInput{Action: platformv1.EncryptionActionRevert, Secret: chain.one}, "no rotation"},
		{"revert too late", rotationInput{Action: platformv1.EncryptionActionRevert, Secret: chain.promoted, Status: phaseStatus(platformv1.RotationRemovingKey)}, "already removed"},
	}
	for _, c := range cases {
		c.in.Random = rand.Reader
		got := nextRotation(c.in)
		if !got.ClearAction || got.Secret != nil || got.Grant != "" || got.Rewrite {
			t.Errorf("%s: decision %+v", c.name, got)
		}
		if got.Status.Phase != c.in.Status.Phase || !strings.Contains(got.Status.Message, c.message) {
			t.Errorf("%s: status %+v", c.name, got.Status)
		}
	}
}

func TestRotationWithoutActionAndIdleChangesNothing(t *testing.T) {
	chain := newConfigChain(t)
	got := decideRotation(rotationInput{Secret: chain.one, Hosts: []platformv1.Host{controlPlaneHost("a", "x")}, Now: rotationNow})
	if got.Status.Phase != "" || got.ClearAction || got.Secret != nil || got.Grant != "" {
		t.Fatalf("decision %+v", got)
	}
}

func TestAddingKeyGrantsTheFirstHostByName(t *testing.T) {
	chain := newConfigChain(t)
	old := encryption.Hash(chain.one)
	hosts := []platformv1.Host{controlPlaneHost("b", old), controlPlaneHost("a", old)}
	got := decideRotation(rotationInput{Status: phaseStatus(platformv1.RotationAddingKey), Secret: chain.added, Hosts: hosts, Now: rotationNow, Random: rand.Reader})
	if got.Grant != "a" || got.GrantHash != encryption.Hash(chain.added) || got.Secret != nil {
		t.Fatalf("decision %+v", got)
	}
	if got.Status.Phase != platformv1.RotationAddingKey {
		t.Fatalf("phase %q", got.Status.Phase)
	}
}

func TestAddingKeyWritesTheSecretBeforeAnyGrant(t *testing.T) {
	chain := newConfigChain(t)
	hosts := []platformv1.Host{controlPlaneHost("a", encryption.Hash(chain.one))}
	got := decideRotation(rotationInput{Status: phaseStatus(platformv1.RotationAddingKey), Secret: chain.one, Hosts: hosts, Now: rotationNow, Random: rand.Reader})
	if got.Grant != "" || !slices.Equal(keysOf(t, got.Secret), []string{"key1", "key2"}) {
		t.Fatalf("decision %+v", got)
	}
}

func TestOneGrantAtATime(t *testing.T) {
	chain := newConfigChain(t)
	old, want := encryption.Hash(chain.one), encryption.Hash(chain.added)
	hosts := []platformv1.Host{withGrant(controlPlaneHost("a", old), want), controlPlaneHost("b", old)}
	got := decideRotation(rotationInput{Status: phaseStatus(platformv1.RotationAddingKey), Secret: chain.added, Hosts: hosts, Now: rotationNow, Random: rand.Reader})
	if got.Grant != "" || !strings.Contains(got.Status.Message, "a") {
		t.Fatalf("decision %+v", got)
	}
}

func TestARestartPendingHostIsNotConverged(t *testing.T) {
	chain := newConfigChain(t)
	want := encryption.Hash(chain.added)
	pending := withGrant(controlPlaneHost("a", want), want)
	pending.Status.Encryption.RestartPending = true
	got := decideRotation(rotationInput{Status: phaseStatus(platformv1.RotationAddingKey), Secret: chain.added, Hosts: []platformv1.Host{pending}, Now: rotationNow, Random: rand.Reader})
	if got.Status.Phase != platformv1.RotationAddingKey || got.Grant != "" {
		t.Fatalf("decision %+v", got)
	}
}

func TestNoGrantWhileEtcdIsUnhealthy(t *testing.T) {
	chain := newConfigChain(t)
	old, want := encryption.Hash(chain.one), encryption.Hash(chain.added)
	sick := controlPlaneHost("c", want)
	sick.Status.Checks.EtcdHealthy = false
	hosts := []platformv1.Host{controlPlaneHost("a", want), controlPlaneHost("b", old), sick}
	got := decideRotation(rotationInput{Status: phaseStatus(platformv1.RotationAddingKey), Secret: chain.added, Hosts: hosts, Now: rotationNow, Random: rand.Reader})
	if got.Grant != "" || !strings.Contains(got.Status.Message, "etcd") {
		t.Fatalf("decision %+v", got)
	}
}

func TestAFailedHostStallsTheRotation(t *testing.T) {
	chain := newConfigChain(t)
	old, want := encryption.Hash(chain.one), encryption.Hash(chain.added)
	failed := withGrant(controlPlaneHost("a", old), want)
	failed.Status.Encryption.FailedHash = want
	got := decideRotation(rotationInput{Status: phaseStatus(platformv1.RotationAddingKey), Secret: chain.added, Hosts: []platformv1.Host{failed, controlPlaneHost("b", old)}, Now: rotationNow, Random: rand.Reader})
	if got.Grant != "" || !strings.Contains(got.Status.Message, "failed") {
		t.Fatalf("decision %+v", got)
	}
}

func TestWorkerHostsDoNotCount(t *testing.T) {
	chain := newConfigChain(t)
	want := encryption.Hash(chain.added)
	worker := platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "w"}, Spec: platformv1.HostSpec{Roles: []string{"workload"}}}
	got := decideRotation(rotationInput{Status: phaseStatus(platformv1.RotationAddingKey), Secret: chain.added, Hosts: []platformv1.Host{worker, controlPlaneHost("a", want)}, Now: rotationNow, Random: rand.Reader})
	if got.Status.Phase != platformv1.RotationPromotingKey {
		t.Fatalf("phase %q", got.Status.Phase)
	}
}

func TestPhasesAdvanceOnlyWhenEveryHostConverged(t *testing.T) {
	chain := newConfigChain(t)
	cases := []struct {
		name   string
		status platformv1.EncryptionRotationStatus
		secret []byte
		next   string
	}{
		{"adding to promoting", phaseStatus(platformv1.RotationAddingKey), chain.added, platformv1.RotationPromotingKey},
		{"adding resumes with the secret one step ahead", phaseStatus(platformv1.RotationAddingKey), chain.promoted, platformv1.RotationPromotingKey},
		{"promoting to rewriting", phaseStatus(platformv1.RotationPromotingKey), chain.promoted, platformv1.RotationRewritingSecrets},
	}
	for _, c := range cases {
		hosts := []platformv1.Host{controlPlaneHost("a", encryption.Hash(c.secret)), controlPlaneHost("b", encryption.Hash(c.secret))}
		got := decideRotation(rotationInput{Status: c.status, Secret: c.secret, Hosts: hosts, Now: rotationNow, Random: rand.Reader})
		if got.Status.Phase != c.next || got.Secret != nil || got.Grant != "" {
			t.Errorf("%s: decision %+v", c.name, got)
		}
	}
}

func TestPromotingWritesTheSecretFirst(t *testing.T) {
	chain := newConfigChain(t)
	hosts := []platformv1.Host{controlPlaneHost("a", encryption.Hash(chain.added))}
	got := decideRotation(rotationInput{Status: phaseStatus(platformv1.RotationPromotingKey), Secret: chain.added, Hosts: hosts, Now: rotationNow, Random: rand.Reader})
	if got.Grant != "" || !slices.Equal(keysOf(t, got.Secret), []string{"key2", "key1"}) {
		t.Fatalf("decision %+v", got)
	}
}

func TestRewritingRunsOnlyOnConvergedHosts(t *testing.T) {
	chain := newConfigChain(t)
	want := encryption.Hash(chain.promoted)
	ready := decideRotation(rotationInput{Status: phaseStatus(platformv1.RotationRewritingSecrets), Secret: chain.promoted, Hosts: []platformv1.Host{controlPlaneHost("a", want)}, Now: rotationNow, Random: rand.Reader})
	if !ready.Rewrite || ready.Status.Phase != platformv1.RotationRewritingSecrets {
		t.Fatalf("decision %+v", ready)
	}
	behind := decideRotation(rotationInput{Status: phaseStatus(platformv1.RotationRewritingSecrets), Secret: chain.promoted, Hosts: []platformv1.Host{controlPlaneHost("a", "other")}, Now: rotationNow, Random: rand.Reader})
	if behind.Rewrite || behind.Grant != "a" {
		t.Fatalf("decision %+v", behind)
	}
}

func TestFinishRewriteMovesToRemovingKey(t *testing.T) {
	got := finishRewrite(phaseStatus(platformv1.RotationRewritingSecrets), 12)
	if got.Phase != platformv1.RotationRemovingKey || got.RewrittenSecrets != 12 {
		t.Fatalf("status %+v", got)
	}
}

func TestRemovingKeyDropsTheOldKeyThenEnds(t *testing.T) {
	chain := newConfigChain(t)
	status := phaseStatus(platformv1.RotationRemovingKey)
	write := decideRotation(rotationInput{Status: status, Secret: chain.promoted, Hosts: []platformv1.Host{controlPlaneHost("a", encryption.Hash(chain.promoted))}, Now: rotationNow, Random: rand.Reader})
	if write.Grant != "" || !slices.Equal(keysOf(t, write.Secret), []string{"key2"}) {
		t.Fatalf("decision %+v", write)
	}
	done := encryption.Hash(chain.removed)
	hosts := []platformv1.Host{withGrant(controlPlaneHost("a", done), done), controlPlaneHost("b", done)}
	end := decideRotation(rotationInput{Status: status, Secret: chain.removed, Hosts: hosts, Now: rotationNow, Random: rand.Reader})
	if end.Status.Phase != "" || end.Status.LastRotatedAt == nil || !end.Status.LastRotatedAt.Time.Equal(rotationNow) {
		t.Fatalf("status %+v", end.Status)
	}
	if !slices.Equal(end.Revoke, []string{"a"}) {
		t.Fatalf("revoke %v", end.Revoke)
	}
}

func TestStaleGrantsAreRevokedAndTheCurrentOneStays(t *testing.T) {
	chain := newConfigChain(t)
	want := encryption.Hash(chain.added)
	hosts := []platformv1.Host{withGrant(controlPlaneHost("a", want), want), withHandled(withGrant(controlPlaneHost("b", want), "stale"), "stale")}
	got := decideRotation(rotationInput{Status: phaseStatus(platformv1.RotationAddingKey), Secret: chain.added, Hosts: hosts, Now: rotationNow, Random: rand.Reader})
	if !slices.Equal(got.Revoke, []string{"b"}) || got.Grant != "" || got.Status.Phase != platformv1.RotationAddingKey {
		t.Fatalf("decision %+v", got)
	}
}

func TestRevertInAddingKeyRemovesTheNewKey(t *testing.T) {
	chain := newConfigChain(t)
	got := decideRotation(rotationInput{Action: platformv1.EncryptionActionRevert, Status: phaseStatus(platformv1.RotationAddingKey), Secret: chain.added, Now: rotationNow, Random: rand.Reader})
	want := platformv1.EncryptionRotationStatus{Phase: platformv1.RotationRemovingKey, OldKey: "key2", NewKey: "key1", Reverting: true}
	if got.Status.Phase != want.Phase || got.Status.OldKey != want.OldKey || got.Status.NewKey != want.NewKey || !got.Status.Reverting || !got.ClearAction {
		t.Fatalf("decision %+v", got)
	}
	if !slices.Equal(keysOf(t, got.Secret), []string{"key1"}) {
		t.Fatalf("secret keys %v", keysOf(t, got.Secret))
	}
}

func TestRevertAfterPromoteSwapsTheRoles(t *testing.T) {
	chain := newConfigChain(t)
	for _, phase := range []string{platformv1.RotationPromotingKey, platformv1.RotationRewritingSecrets} {
		got := decideRotation(rotationInput{Action: platformv1.EncryptionActionRevert, Status: phaseStatus(phase), Secret: chain.promoted, Now: rotationNow, Random: rand.Reader})
		if got.Status.Phase != platformv1.RotationPromotingKey || got.Status.OldKey != "key2" || got.Status.NewKey != "key1" || !got.Status.Reverting {
			t.Fatalf("%s: status %+v", phase, got.Status)
		}
		if !slices.Equal(keysOf(t, got.Secret), []string{"key1", "key2"}) {
			t.Fatalf("%s: secret keys %v", phase, keysOf(t, got.Secret))
		}
	}
}

func TestSecondRevertIsIgnored(t *testing.T) {
	chain := newConfigChain(t)
	status := phaseStatus(platformv1.RotationPromotingKey)
	status.Reverting = true
	got := decideRotation(rotationInput{Action: platformv1.EncryptionActionRevert, Status: status, Secret: chain.added, Now: rotationNow, Random: rand.Reader})
	if got.Status.OldKey != "key1" || !got.ClearAction || !strings.Contains(got.Status.Message, "already") {
		t.Fatalf("decision %+v", got)
	}
}

func TestAMissingSecretStallsARunningRotation(t *testing.T) {
	got := decideRotation(rotationInput{Status: phaseStatus(platformv1.RotationAddingKey), Now: rotationNow, Random: rand.Reader})
	if got.Secret != nil || got.Grant != "" || !strings.Contains(got.Status.Message, "missing") {
		t.Fatalf("decision %+v", got)
	}
}

func notReadyNode(name string) corev1.Node {
	return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse, LastHeartbeatTime: metav1.NewTime(rotationNow)}}}}
}

func TestNoGrantWhileAControlPlaneNodeIsNotReady(t *testing.T) {
	chain := newConfigChain(t)
	old, want := encryption.Hash(chain.one), encryption.Hash(chain.added)
	hosts := []platformv1.Host{controlPlaneHost("a", old), controlPlaneHost("b", old), controlPlaneHost("c", old)}
	got := decideRotation(rotationInput{Status: phaseStatus(platformv1.RotationAddingKey), Secret: chain.added, Hosts: hosts, Nodes: []corev1.Node{notReadyNode("c")}, Now: rotationNow, Random: rand.Reader})
	if got.Grant != "" || got.Stalled != "WaitingForEtcd" || !strings.Contains(got.Status.Message, "not Ready") || got.GrantHash == want {
		t.Fatalf("decision %+v", got)
	}
}

func TestNoGrantWhenTheEtcdMemberCountIsShort(t *testing.T) {
	chain := newConfigChain(t)
	old := encryption.Hash(chain.one)
	hosts := []platformv1.Host{controlPlaneHost("a", old), controlPlaneHost("b", old), controlPlaneHost("c", old)}
	for index := range hosts {
		hosts[index].Status.Checks.EtcdMembers = 2
	}
	got := decideRotation(rotationInput{Status: phaseStatus(platformv1.RotationAddingKey), Secret: chain.added, Hosts: hosts, Now: rotationNow, Random: rand.Reader})
	if got.Grant != "" || got.Stalled != "WaitingForEtcd" || !strings.Contains(got.Status.Message, "2 of 3") {
		t.Fatalf("decision %+v", got)
	}
}

func TestARunningRotationPausesWhileAReleaseIsApplied(t *testing.T) {
	hosts, nodes := threeFresh(t)
	in := gateInput(t, hosts, nodes)
	in.Applying = true
	got := nextRotation(in)
	if got.Grant != "" || got.Secret != nil || got.Rewrite || !strings.Contains(got.Status.Message, "release is being applied") {
		t.Fatalf("decision %+v", got)
	}
	in.Applying = false
	if got := nextRotation(in); got.Grant != "a" {
		t.Fatalf("the rotation resumes once the apply ends: %+v", got)
	}
}
