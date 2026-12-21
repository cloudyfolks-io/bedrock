package operator

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The dead-host path of a 3-host cluster: --dead removes the down host and
// walks every step to the end with PGs that stay undersized. A run stopped
// after the checks resumes without --dead and does the same.
func TestRemoveHostDeadRemovesADeadHostFromThreeHosts(t *testing.T) {
	w := newDeadHostWorld(t, 3, true)
	w.ceph.status, w.ceph.pools, w.ceph.neverSafe = undersizedCephStatusJSON, twoPoolsJSON, true
	ctx, cancel := context.WithTimeout(w.ctx, 10*time.Second)
	defer cancel()

	// The first run stops while the operator has not dropped n3 from the
	// CephCluster yet.
	first, stop := context.WithCancel(ctx)
	w.onDrop = stop
	dead := w.env
	dead.Dead = true
	err := RemoveHost(first, dead, "n3")
	var incomplete *RemovalIncompleteError
	if !errors.As(err, &incomplete) || incomplete.Step != "ceph osd out" {
		t.Fatalf("first run: %v\nlogs %v", err, w.logs)
	}
	for _, want := range []string{
		"warning: etcd: removing n3 leaves 2 controllers; 2 etcd members tolerate no failure, a highly available control plane needs 3",
		"warning: ceph: pools bedrock-block, .mgr have size 3, only 2 OSD hosts would remain; 3 copies do not fit on 2 hosts",
		"n3: checks passed with --dead, removal started; the cluster stays degraded until the replacement joins",
	} {
		if !slices.Contains(w.logs, want) {
			t.Errorf("missing log %q in %v", want, w.logs)
		}
	}

	// The operator drops n3; the second run has no --dead and resumes.
	w.onDrop = nil
	var cluster unstructured.Unstructured
	cluster.SetGroupVersionKind(cephClusterGVK)
	if err := w.c.Get(ctx, client.ObjectKey{Namespace: storageNamespace, Name: storageNamespace}, &cluster); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedSlice(cluster.Object, []any{map[string]any{"name": "n1"}, map[string]any{"name": "n2"}}, "spec", "storage", "nodes"); err != nil {
		t.Fatal(err)
	}
	if err := w.c.Update(ctx, &cluster); err != nil {
		t.Fatal(err)
	}
	w.logs = nil
	if err := RemoveHost(ctx, w.env, "n3"); err != nil {
		t.Fatalf("resume: %v\nlogs %v", err, w.logs)
	}
	w.mustBeGone()
	if !slices.Equal(w.ceph.mons, []string{"a", "b"}) {
		t.Errorf("monmap %v", w.ceph.mons)
	}
	for _, want := range []string{
		"n3: resuming the removal",
		"only 2 OSD hosts remain for pools of size 3: every PG is active; the pools stay undersized until the replacement joins",
		"The cluster is degraded: 2 controllers, which tolerate no further failure; 2 OSD hosts for pools of size 3, so the pools keep fewer copies than storage.replicas. Join the replacement host now (see docs/runbooks/remove-host.md)",
	} {
		if !slices.Contains(w.logs, want) {
			t.Errorf("missing log %q in %v", want, w.logs)
		}
	}
	for _, want := range []string{
		"rook-ceph-operator-1: ceph osd crush reweight osd.2 0 --connect-timeout=10 " + rookConfFlag,
		"rook-ceph-operator-1: ceph osd out 2 --connect-timeout=10 " + rookConfFlag,
		"rook-ceph-operator-1: ceph osd purge 2 --yes-i-really-mean-it --connect-timeout=10 " + rookConfFlag,
		"rook-ceph-operator-1: ceph mon remove c --connect-timeout=10 " + rookConfFlag,
		"rook-ceph-operator-1: ceph osd crush rm n3 --connect-timeout=10 " + rookConfFlag,
		"ovn-central-1: ovn-appctl -t /var/run/ovn/ovnnb_db.ctl cluster/kick OVN_Northbound c3",
	} {
		if !slices.Contains(w.ceph.calls, want) {
			t.Errorf("missing call %q", want)
		}
	}
	if !slices.Contains(w.local, "/usr/local/bin/k0s etcd leave --peer-address 10.0.0.3") {
		t.Errorf("etcd leave missing: %v", w.local)
	}
}

// --dead is only for a host that is down: a live host has the safe path,
// join the replacement first.
func TestRemoveHostRefusesDeadForAReadyHost(t *testing.T) {
	w := newDeadHostWorld(t, 3, false)
	var node corev1.Node
	if err := w.c.Get(w.ctx, client.ObjectKey{Name: "n3"}, &node); err != nil {
		t.Fatal(err)
	}
	node.Status.Conditions[0].Status = corev1.ConditionTrue
	if err := w.c.Status().Update(w.ctx, &node); err != nil {
		t.Fatal(err)
	}
	w.ceph.tree["n3"][0].Up = true
	w.ceph.pools = twoPoolsJSON
	dead := w.env
	dead.Dead = true
	err := RemoveHost(w.ctx, dead, "n3")
	var refused *RemovalRefusedError
	if !errors.As(err, &refused) || len(refused.Problems) == 0 || refused.Problems[0] != "--dead: n3 is Ready; --dead is only for a host that is down. Join the replacement host first and wait for HEALTH_OK, then remove n3 without --dead" {
		t.Fatalf("err %v", err)
	}
	w.mustNotChange()
}

// --dead turns only the degraded problems into warnings: the hard ones
// still refuse.
func TestRemoveHostDeadKeepsTheHardProblems(t *testing.T) {
	w := newDeadHostWorld(t, 3, false)
	w.ceph.pools = twoPoolsJSON
	// 4 PGs below min_size: I/O stopped for them.
	w.ceph.status = strings.Replace(undersizedCephStatusJSON, `"active+undersized+degraded","count":64`, `"active+undersized+degraded","count":60},{"state_name":"undersized+degraded+peered","count":4`, 1)
	dead := w.env
	dead.Dead = true
	err := RemoveHost(w.ctx, dead, "n3")
	var refused *RemovalRefusedError
	if !errors.As(err, &refused) || !slices.Contains(refused.Problems, "ceph: 4 of 64 PGs are not active. Wait until Ceph has recovered them") {
		t.Fatalf("err %v", err)
	}
	if !strings.Contains(err.Error(), "--dead does not lift the other problems above.") {
		t.Errorf("refusal %q", err.Error())
	}
	w.mustNotChange()

	hosts, nodes := removalControllers(3, true)
	nodes[1] = removalNode("n2", "10.0.0.2", false)
	nodes[2] = removalNode("n3", "10.0.0.3", false)
	hard, degraded := removalGate(removalFacts{Target: targetOf("n3", &hosts[2], &nodes[2]), Hosts: hosts, Nodes: nodes})
	if !slices.Equal(hard, []string{"etcd: the controller n2 is not Ready. Bring it back to Ready first"}) || len(degraded) != 1 {
		t.Fatalf("hard %q degraded %q", hard, degraded)
	}
	hosts, nodes = removalControllers(1, true)
	if hard, _ := removalGate(removalFacts{Target: targetOf("n1", &hosts[0], &nodes[0]), Hosts: hosts, Nodes: nodes}); len(hard) != 1 || !strings.Contains(hard[0], "only controller") {
		t.Fatalf("only controller: %q", hard)
	}
	if _, degraded := removalGate(removalFacts{Target: targetOf("n2", nil, nil), Ceph: &cephRemovalFacts{Report: removalCleanReport(64), Tree: crushTreeOf("n1", "n2"), Pools: []cephPool{{Name: "block", Size: 3, MinSize: 2}}}}); len(degraded) != 0 {
		t.Fatalf("min_size not met is hard, not degraded: %q", degraded)
	}
}

// --dead says that the host is powered off. If its Node is Ready again at
// the stop step, the removal must not go on (nor ask to stop it).
func TestRemoveWaitStoppedOfADeadHostThatIsReadyAgain(t *testing.T) {
	w := newDeadHostWorld(t, 3, false)
	target := targetOf("n3", nil, nil)
	dead := w.env
	dead.Dead = true
	if err := waitStopped(w.ctx, dead, target); err != nil {
		t.Fatalf("a NotReady host must pass at once: %v", err)
	}
	var node corev1.Node
	if err := w.c.Get(w.ctx, client.ObjectKey{Name: "n3"}, &node); err != nil {
		t.Fatal(err)
	}
	node.Status.Conditions[0].Status = corev1.ConditionTrue
	if err := w.c.Status().Update(w.ctx, &node); err != nil {
		t.Fatal(err)
	}
	err := waitStopped(w.ctx, dead, target)
	if err == nil || !strings.Contains(err.Error(), "n3 is Ready again although --dead said it is powered off") || slices.ContainsFunc(w.logs, func(l string) bool { return strings.Contains(l, "Stop it now") }) {
		t.Fatalf("err %v logs %v", err, w.logs)
	}
}
