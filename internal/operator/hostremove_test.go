package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

func removalHost(name string, healthy bool, roles ...string) platformv1.Host {
	return platformv1.Host{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       platformv1.HostSpec{Roles: roles, Storage: platformv1.HostStorageSpec{Devices: []string{"/dev/sdb"}}},
		Status:     platformv1.HostStatus{Checks: &platformv1.HostChecks{EtcdHealthy: healthy, EtcdMembers: 3}},
	}
}

func removalNode(name, address string, ready bool) corev1.Node {
	status := corev1.ConditionTrue
	if !ready {
		status = corev1.ConditionFalse
	}
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{
			hostnameLabel: name, "fabric/role": "master",
			"bedrock.cloudyfolks.io/role-control-plane": "true", "bedrock.cloudyfolks.io/role-ceph-osd": "true",
		}},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}},
			Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: address}},
		},
	}
}

func removalControllers(n int, healthy bool) ([]platformv1.Host, []corev1.Node) {
	var hosts []platformv1.Host
	var nodes []corev1.Node
	for i := 1; i <= n; i++ {
		name := fmt.Sprintf("n%d", i)
		hosts = append(hosts, removalHost(name, healthy, platformv1.RoleControlPlane, platformv1.RoleCephOSD))
		nodes = append(nodes, removalNode(name, fmt.Sprintf("10.0.0.%d", i), true))
	}
	return hosts, nodes
}

func crushTreeOf(hosts ...string) crushTree {
	tree := crushTree{Hosts: map[string][]crushOSD{}}
	for i, host := range hosts {
		tree.Hosts[host] = []crushOSD{{ID: i, Host: host, Up: true, Reweight: 1}}
	}
	return tree
}

func removalCleanReport(pgs int64) cephReport {
	return cephReport{Health: cephHealthOK, PGs: pgs, CleanPGs: pgs, ActivePGs: pgs, UpOSDs: 4}
}

func TestRemovalGateKeepsEtcdQuorum(t *testing.T) {
	hosts, nodes := removalControllers(3, true)
	problems := removalProblems(removalFacts{Target: targetOf("n3", &hosts[2], &nodes[2]), Hosts: hosts, Nodes: nodes})
	if len(problems) != 1 || !strings.Contains(problems[0], "leaves 2 controllers") {
		t.Fatalf("problems %v, want the HA refusal", problems)
	}
	hosts, nodes = removalControllers(4, true)
	if problems := removalProblems(removalFacts{Target: targetOf("n4", &hosts[3], &nodes[3]), Hosts: hosts, Nodes: nodes}); len(problems) != 0 {
		t.Fatalf("4 to 3 controllers: %v", problems)
	}
	hosts, nodes = removalControllers(2, true)
	if problems := removalProblems(removalFacts{Target: targetOf("n2", &hosts[1], &nodes[1]), Hosts: hosts, Nodes: nodes}); len(problems) != 0 {
		t.Fatalf("2 to 1 controllers: %v", problems)
	}
	hosts, nodes = removalControllers(1, true)
	if problems := removalProblems(removalFacts{Target: targetOf("n1", &hosts[0], &nodes[0]), Hosts: hosts, Nodes: nodes}); len(problems) != 1 || !strings.Contains(problems[0], "only controller") {
		t.Fatalf("only controller: %v", problems)
	}
}

func TestRemovalGateNeedsTheOtherControllersHealthy(t *testing.T) {
	hosts, nodes := removalControllers(4, true)
	hosts[0].Status.Checks.EtcdHealthy = false
	nodes[1] = removalNode("n2", "10.0.0.2", false)
	hosts[3].Status.Checks.EtcdHealthy = false
	problems := removalProblems(removalFacts{Target: targetOf("n4", &hosts[3], &nodes[3]), Hosts: hosts, Nodes: nodes})
	want := []string{"etcd: the controller n1 reports etcd as unhealthy. Repair its etcd member first (see docs/runbooks/replace-etcd-member.md)", "etcd: the controller n2 is not Ready. Bring it back to Ready first"}
	if !slices.Equal(problems, want) {
		t.Fatalf("problems %v, want %v (the target's own health must not count)", problems, want)
	}
}

func TestRemovalGateKeepsCephPoolsPlaceable(t *testing.T) {
	worker := platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "w1"}, Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleWorkload}}}
	pools := []cephPool{{Name: "block", Size: 3, MinSize: 2}}
	cases := map[string]struct {
		target removalTarget
		ceph   cephRemovalFacts
		want   string
	}{
		"three hosts, size three":   {targetOf("n3", &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "n3"}, Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleCephOSD}}}, nil), cephRemovalFacts{Report: removalCleanReport(64), Tree: crushTreeOf("n1", "n2", "n3"), Pools: pools}, "ceph: pool block has size 3, only 2 OSD hosts would remain; 3 copies do not fit on 2 hosts"},
		"under min_size":            {targetOf("n2", nil, nil), cephRemovalFacts{Report: removalCleanReport(64), Tree: crushTreeOf("n1", "n2"), Pools: pools}, "ceph: pool block needs 2 hosts for min_size, only 1 OSD hosts would remain; I/O would stop. Add an OSD host first"},
		"four hosts":                {targetOf("n4", nil, nil), cephRemovalFacts{Report: removalCleanReport(64), Tree: crushTreeOf("n1", "n2", "n3", "n4"), Pools: pools}, ""},
		"PGs not clean":             {targetOf("n4", nil, nil), cephRemovalFacts{Report: cephReport{Health: "HEALTH_WARN", PGs: 64, CleanPGs: 60, ActivePGs: 64}, Tree: crushTreeOf("n1", "n2", "n3", "n4"), Pools: pools}, "ceph: 4 of 64 PGs are not active+clean. Wait until every PG is active+clean"},
		"three hosts, two pools":    {targetOf("n3", nil, nil), cephRemovalFacts{Report: removalCleanReport(64), Tree: crushTreeOf("n1", "n2", "n3"), Pools: []cephPool{{Name: "bedrock-block", Size: 3, MinSize: 2}, {Name: ".mgr", Size: 3, MinSize: 2}}}, "ceph: pools bedrock-block, .mgr have size 3, only 2 OSD hosts would remain; 3 copies do not fit on 2 hosts"},
		"under min_size, two pools": {targetOf("n2", nil, nil), cephRemovalFacts{Report: removalCleanReport(64), Tree: crushTreeOf("n1", "n2"), Pools: []cephPool{{Name: "bedrock-block", Size: 3, MinSize: 2}, {Name: ".mgr", Size: 3, MinSize: 2}}}, "ceph: pools bedrock-block, .mgr need 2 hosts for min_size, only 1 OSD hosts would remain; I/O would stop. Add an OSD host first"},
		"worker without OSDs":       {targetOf("w1", &worker, nil), cephRemovalFacts{Report: cephReport{Health: "HEALTH_WARN", PGs: 64, CleanPGs: 1, ActivePGs: 1}, Tree: crushTreeOf("n1"), Pools: pools}, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ceph := tc.ceph
			problems := removalProblems(removalFacts{Target: tc.target, Ceph: &ceph})
			if got := strings.Join(problems, "; "); got != tc.want {
				t.Fatalf("problems %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRemovalGateCountsTheHostsOfADeviceClass(t *testing.T) {
	tree := crushTreeOf("n1", "n2", "n3", "n4")
	for host, osds := range tree.Hosts {
		osds[0].Class = "ssd"
		if host == "n4" {
			osds[0].Class = "hdd"
		}
	}
	pools := []cephPool{{Name: "bedrock-class-ssd", Size: 3, MinSize: 2, Class: "ssd"}, {Name: "bulk", Size: 1, MinSize: 1}}
	problems := removalProblems(removalFacts{Target: targetOf("n3", nil, nil), Ceph: &cephRemovalFacts{Report: removalCleanReport(64), Tree: tree, Pools: pools}})
	want := "ceph: pool bedrock-class-ssd has size 3, only 2 OSD hosts of the device class ssd would remain; 3 copies do not fit on 2 hosts"
	if got := strings.Join(problems, "; "); got != want {
		t.Fatalf("problems %q, want %q", got, want)
	}
	if problems := removalProblems(removalFacts{Target: targetOf("n4", nil, nil), Ceph: &cephRemovalFacts{Report: removalCleanReport(64), Tree: tree, Pools: pools}}); len(problems) != 0 {
		t.Fatalf("a host without that class: %v", problems)
	}
	if left, size, short := tooSmall(tree, "n3", pools); !short || left != 2 || size != 3 {
		t.Fatalf("left %d size %d short %v", left, size, short)
	}
}

func TestPoolsGetTheDeviceClassOfTheirRule(t *testing.T) {
	pools := []cephPool{{Name: "a", Rule: 0}, {Name: "b", Rule: 1}}
	classed, err := withClasses(pools, []byte(`[{"rule_id":0,"steps":[{"op":"take","item_name":"default"}]},{"rule_id":1,"steps":[{"op":"take","item_name":"default~ssd"}]}]`))
	if err != nil || classed[0].Class != "" || classed[1].Class != "ssd" {
		t.Fatalf("%v %+v", err, classed)
	}
}

func TestRemovalGateAcceptsADeadHostWhilePGsRecover(t *testing.T) {
	tree := crushTreeOf("n1", "n2", "n3", "n4")
	tree.Hosts["n4"][0].Up = false
	pools := []cephPool{{Name: "block", Size: 3, MinSize: 2}}
	recovering := cephReport{Health: "HEALTH_WARN", PGs: 64, CleanPGs: 40, ActivePGs: 64}
	if problems := removalProblems(removalFacts{Target: targetOf("n4", nil, nil), Ceph: &cephRemovalFacts{Report: recovering, Tree: tree, Pools: pools}}); len(problems) != 0 {
		t.Fatalf("dead host with active PGs: %v", problems)
	}
	stuck := cephReport{Health: "HEALTH_ERR", PGs: 64, CleanPGs: 40, ActivePGs: 60}
	problems := removalProblems(removalFacts{Target: targetOf("n4", nil, nil), Ceph: &cephRemovalFacts{Report: stuck, Tree: tree, Pools: pools}})
	if len(problems) != 1 || problems[0] != "ceph: 4 of 64 PGs are not active. Wait until Ceph has recovered them" {
		t.Fatalf("dead host with inactive PGs: %v", problems)
	}
}

func TestParseCrushTreeGroupsOSDsByHost(t *testing.T) {
	raw := `{"nodes":[{"id":-1,"name":"default","type":"root","children":[-3,-5]},
	{"id":-3,"name":"n1","type":"host","children":[1,0]},{"id":-5,"name":"n2-example-com","type":"host","children":[2]},
	{"id":0,"name":"osd.0","type":"osd","status":"up","reweight":1},{"id":1,"name":"osd.1","type":"osd","status":"down","reweight":0},
	{"id":2,"name":"osd.2","type":"osd","status":"up","reweight":1}],"stray":[]}`
	tree, err := parseCrushTree([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	want := []crushOSD{{ID: 0, Host: "n1", Up: true, Reweight: 1}, {ID: 1, Host: "n1"}}
	if got := tree.osds("n1"); !slices.Equal(got, want) {
		t.Fatalf("n1 %v, want %v", got, want)
	}
	if got := tree.dataHosts("n1"); !slices.Equal(got, []string{"n2-example-com"}) {
		t.Fatalf("data hosts %v", got)
	}
	if crushName("n2.example.com") != "n2-example-com" {
		t.Fatal("crush name must replace dots like Rook")
	}
}

func TestParseRaftServersFindsIDsAndAddresses(t *testing.T) {
	status := `f8a3
Name: OVN_Northbound
Cluster ID: 4e1d (4e1d0b61-0a40-4dbb-b4b1-5a56c9b62d5b)
Server ID: f8a3 (f8a3a9f2-1c56-4bb0-8f44-9a1fc63c5ab1)
Address: ssl:[10.0.0.1]:6643
Status: cluster member
Role: leader
Servers:
    f8a3 (f8a3 at ssl:[10.0.0.1]:6643) (self) next_index=12 match_index=11
    1b2c (1b2c at ssl:[10.0.0.4]:6643) next_index=12 match_index=11 last msg 200 ms ago
    9d0e (9d0e at tcp:10.0.0.2:6643) next_index=12 match_index=11 last msg 100 ms ago
`
	got := parseRaftServers([]byte(status))
	want := []raftMember{{"f8a3", "10.0.0.1"}, {"1b2c", "10.0.0.4"}, {"9d0e", "10.0.0.2"}}
	if !slices.Equal(got, want) {
		t.Fatalf("servers %v, want %v", got, want)
	}
}

func TestOSDHostsLeaveOutARemovingHost(t *testing.T) {
	a := removalHost("a", true, platformv1.RoleCephOSD)
	b := removalHost("b", true, platformv1.RoleCephOSD)
	b.Annotations = map[string]string{HostRemovingAnnotation: "2026-12-09T00:00:00Z"}
	got := osdHosts([]platformv1.Host{a, b})
	if len(got) != 1 || got[0].Name != "a" {
		t.Fatalf("osd hosts %v", got)
	}
}

// removalCeph is a small Ceph and OVN that answers the commands RemoveHost runs.
type removalCeph struct {
	tree     map[string][]crushOSD
	safeWait int
	downs    int
	mons     []string
	// noConf fails that many ceph calls as a new operator pod does
	// before it writes the Ceph configuration.
	noConf int
	calls  []string
	// host and osd are the target and its OSD; n4 and 3 when empty.
	host string
	osd  int
	// status and pools answer ceph status and ceph osd pool ls detail;
	// a clean status and one size-3 pool when empty.
	status string
	pools  string
	// neverSafe fails every ceph osd safe-to-destroy.
	neverSafe bool
}

func (f *removalCeph) target() (string, string) {
	if f.host == "" {
		return "n4", "3"
	}
	return f.host, fmt.Sprint(f.osd)
}

func (f *removalCeph) treeJSON() []byte {
	type node struct {
		ID          int     `json:"id"`
		Name        string  `json:"name"`
		Type        string  `json:"type"`
		Children    []int   `json:"children,omitempty"`
		Status      string  `json:"status,omitempty"`
		Reweight    float64 `json:"reweight"`
		CrushWeight float64 `json:"crush_weight"`
	}
	var nodes []node
	bucket := -2
	for _, host := range slices.Sorted(func(yield func(string) bool) {
		for name := range f.tree {
			if !yield(name) {
				return
			}
		}
	}) {
		children := []int{}
		for _, osd := range f.tree[host] {
			children = append(children, osd.ID)
			status := "down"
			if osd.Up {
				status = "up"
			}
			nodes = append(nodes, node{ID: osd.ID, Name: fmt.Sprintf("osd.%d", osd.ID), Type: "osd", Status: status, Reweight: osd.Reweight, CrushWeight: osd.CrushWeight})
		}
		nodes = append(nodes, node{ID: bucket, Name: host, Type: "host", Children: children})
		bucket--
	}
	raw, _ := json.Marshal(map[string]any{"nodes": nodes})
	return raw
}

func (f *removalCeph) exec(_ context.Context, _, pod, _ string, command []string) ([]byte, error) {
	line := strings.Join(command, " ")
	f.calls = append(f.calls, pod+": "+line)
	host, osd := f.target()
	switch {
	case strings.HasPrefix(line, "ceph status"):
		return []byte(cmpOr(f.status, cleanCephStatusJSON)), nil
	case strings.HasPrefix(line, "ceph osd tree"):
		return f.treeJSON(), nil
	case strings.HasPrefix(line, "ceph osd pool ls detail"):
		return []byte(cmpOr(f.pools, `[{"pool_name":"block","size":3,"min_size":2}]`)), nil
	case strings.HasPrefix(line, "ceph osd crush reweight osd."+osd+" 0 "):
		f.tree[host][0].CrushWeight = 0
		return nil, nil
	case strings.HasPrefix(line, "ceph osd out "+osd+" "):
		f.tree[host][0].Reweight = 0
		return nil, nil
	case strings.HasPrefix(line, "ceph osd safe-to-destroy"):
		if f.neverSafe || f.safeWait > 0 || f.tree[host][0].Reweight > 0 {
			f.safeWait--
			return nil, fmt.Errorf("Error EBUSY: OSD(s) %s have 12 pgs currently mapped to them", osd)
		}
		return nil, nil
	case strings.HasPrefix(line, "ceph osd down "+osd+" "):
		f.downs++
		return nil, nil
	case strings.HasPrefix(line, "ceph osd purge "+osd+" "):
		// The OSD pod is still stopping at the first try.
		if f.downs < 2 {
			return nil, fmt.Errorf("Error EBUSY: osd.%s is not `down`.", osd)
		}
		f.tree[host] = nil
		return nil, nil
	case strings.HasPrefix(line, "ceph quorum_status") && f.noConf > 0:
		f.noConf--
		return nil, fmt.Errorf("Error initializing cluster client: ObjectNotFound('RADOS object not found (error calling conf_read_file)')")
	case strings.HasPrefix(line, "ceph quorum_status"):
		mons := make([]map[string]string, 0, len(f.mons))
		for _, mon := range f.mons {
			mons = append(mons, map[string]string{"name": mon})
		}
		raw, _ := json.Marshal(map[string]any{"quorum_names": f.mons, "monmap": map[string]any{"mons": mons}})
		return raw, nil
	case strings.HasPrefix(line, "ceph mon remove "):
		id := command[3]
		f.mons = slices.DeleteFunc(f.mons, func(mon string) bool { return mon == id })
		return nil, nil
	case strings.HasPrefix(line, "ceph osd crush rm "+host+" "):
		delete(f.tree, host)
		return nil, nil
	case strings.Contains(line, "cluster/status"):
		return []byte("Servers:\n    a1 (a1 at ssl:[10.0.0.1]:6643) (self)\n    c3 (c3 at ssl:[10.0.0.3]:6643) next_index=2\n    d4 (d4 at ssl:[10.0.0.4]:6643) next_index=2\n"), nil
	case strings.Contains(line, "cluster/kick"):
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected command %q", line)
}

const cleanCephStatusJSON = `{"health":{"status":"HEALTH_OK"},"osdmap":{"num_up_osds":4},"pgmap":{"num_pgs":64,"misplaced_objects":0,"pgs_by_state":[{"state_name":"active+clean","count":64}]}}`

func removalPod(name, namespace, app, node string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{"app": app}},
		Spec:       corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "c", Image: "i"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
}

func removalDeployment(name, app, node string) *appsv1.Deployment {
	one := int32(1)
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: storageNamespace, Labels: map[string]string{"app": app}},
		Spec:       appsv1.DeploymentSpec{Replicas: &one, Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{NodeSelector: map[string]string{hostnameLabel: node}}}},
	}
}

func TestRemoveHostWalksEveryStepAndResumes(t *testing.T) {
	ctx := context.Background()
	scheme, err := Scheme()
	if err != nil {
		t.Fatal(err)
	}
	hosts, nodes := removalControllers(4, true)
	objects := []client.Object{removalPod("rook-ceph-operator-1", storageNamespace, "rook-ceph-operator", "n1"), removalPod("ovn-central-1", fabricNamespace, ovnCentralDeployment, "n1"), removalPod("ovn-central-4", fabricNamespace, ovnCentralDeployment, "n4"),
		removalDeployment("rook-ceph-osd-3", "rook-ceph-osd", "n4"), removalDeployment("rook-ceph-mon-d", rookMonApp, "n4"), removalDeployment("rook-ceph-mon-a", rookMonApp, "n1")}
	for i := range hosts {
		objects = append(objects, &hosts[i], &nodes[i])
	}
	cluster := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "ceph.rook.io/v1", "kind": "CephCluster", "metadata": map[string]any{"name": storageNamespace, "namespace": storageNamespace},
		"spec": map[string]any{"storage": map[string]any{"nodes": []any{map[string]any{"name": "n1"}, map[string]any{"name": "n2"}, map[string]any{"name": "n3"}}}}}}
	// ovn-central tolerates every NoSchedule taint: an eviction would put it
	// straight back on the cordoned Node, so nothing may wait for it.
	tolerant := objects[2].(*corev1.Pod)
	tolerant.Spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(&corev1.Node{}, &corev1.Pod{}).WithInterceptorFuncs(comesBackAfterEviction).Build()
	if err := c.Create(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	endpoints := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: storageNamespace, Name: rookMonEndpoints}, Data: map[string]string{
		"data":                    "a=10.1.0.1:6789,c=10.1.0.3:6789,d=10.1.0.4:6789",
		"mapping":                 `{"node":{"a":{"Name":"n1"},"c":{"Name":"n3"},"d":{"Name":"n4"}}}`,
		"csi-cluster-config-json": `[{"clusterID":"rook-ceph","monitors":["10.1.0.1:6789","10.1.0.3:6789","10.1.0.4:6789"]}]`,
	}}
	for _, obj := range []client.Object{endpoints, removalDeployment("rook-ceph-operator", "rook-ceph-operator", ""),
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: storageNamespace, Name: "rook-ceph-mon-d"}}} {
		if err := c.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	ceph := &removalCeph{tree: map[string][]crushOSD{}, safeWait: 1, mons: []string{"a", "c", "d"}}
	for i, name := range []string{"n1", "n2", "n3", "n4"} {
		ceph.tree[name] = []crushOSD{{ID: i, Up: true, Reweight: 1, CrushWeight: 0.1}}
	}
	members := map[string]string{"n1": "https://10.0.0.1:2380", "n2": "https://10.0.0.2:2380", "n3": "https://10.0.0.3:2380", "n4": "https://10.0.0.4:2380"}
	var local []string
	run := func(_ context.Context, name string, args ...string) (string, error) {
		local = append(local, name+" "+strings.Join(args, " "))
		if slices.Equal(args, []string{"etcd", "member-list"}) {
			raw, _ := json.Marshal(map[string]any{"members": members})
			return string(raw), nil
		}
		if len(args) == 4 && args[1] == "leave" && args[3] == "10.0.0.4" {
			delete(members, "n4")
			return "", nil
		}
		return "", fmt.Errorf("unexpected %v", args)
	}
	var logs []string
	log := func(line string) {
		logs = append(logs, line)
		switch {
		// The kubelet stops and starts the operator pod; Rook starts a new
		// monitor on another host once it runs again.
		case line == "waiting for the Rook operator to stop":
			if err := c.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph-operator-1", Namespace: storageNamespace}}); err != nil {
				t.Error(err)
			}
		case line == "waiting for the Rook operator to start":
			if err := c.Create(ctx, removalPod("rook-ceph-operator-1", storageNamespace, "rook-ceph-operator", "n1")); err != nil {
				t.Error(err)
			}
			ceph.noConf = 2
		case strings.HasPrefix(line, "waiting for 3 Ceph monitors in quorum"):
			ceph.mons = append(ceph.mons, "e")
		case strings.Contains(line, "Stop it now"):
			var node corev1.Node
			if err := c.Get(ctx, client.ObjectKey{Name: "n4"}, &node); err != nil {
				t.Error(err)
			}
			node.Status.Conditions[0].Status = corev1.ConditionUnknown
			if err := c.Status().Update(ctx, &node); err != nil {
				t.Error(err)
			}
		}
	}
	env := RemoveEnv{Client: c, Exec: ceph.exec, Local: run, Interval: time.Millisecond, Log: log}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := RemoveHost(ctx, env, "n4"); err != nil {
		t.Fatalf("remove: %v\nlogs %v", err, logs)
	}
	for _, obj := range []client.Object{&platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "n4"}}, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n4"}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph-osd-3", Namespace: storageNamespace}}} {
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
			t.Errorf("%T %s still exists: %v", obj, obj.GetName(), err)
		}
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: storageNamespace, Name: "rook-ceph-mon-a"}, &appsv1.Deployment{}); err != nil {
		t.Errorf("the monitor of another host was touched: %v", err)
	}
	for _, obj := range []client.Object{&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph-mon-d", Namespace: storageNamespace}}, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph-mon-d", Namespace: storageNamespace}}} {
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
			t.Errorf("%T %s of the removed monitor still exists: %v", obj, obj.GetName(), err)
		}
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(endpoints), endpoints); err != nil {
		t.Fatal(err)
	}
	if endpoints.Data["data"] != "a=10.1.0.1:6789,c=10.1.0.3:6789" || strings.Contains(endpoints.Data["mapping"], `"d"`) || strings.Contains(endpoints.Data["csi-cluster-config-json"], "10.1.0.4") {
		t.Errorf("monitor d still in %s: %v", rookMonEndpoints, endpoints.Data)
	}
	var operator appsv1.Deployment
	if err := c.Get(ctx, client.ObjectKey{Namespace: storageNamespace, Name: "rook-ceph-operator"}, &operator); err != nil || *operator.Spec.Replicas != 1 {
		t.Errorf("the Rook operator must run again: %v %v", err, operator.Spec.Replicas)
	}
	if !slices.Equal(ceph.mons, []string{"a", "c", "e"}) {
		t.Errorf("monmap %v", ceph.mons)
	}
	for _, want := range []string{
		"rook-ceph-operator-1: ceph mon remove d --connect-timeout=10 " + rookConfFlag,
		"rook-ceph-operator-1: ceph osd crush reweight osd.3 0 --connect-timeout=10 " + rookConfFlag,
		"rook-ceph-operator-1: ceph osd out 3 --connect-timeout=10 " + rookConfFlag,
		"rook-ceph-operator-1: ceph osd purge 3 --yes-i-really-mean-it --connect-timeout=10 " + rookConfFlag,
		"rook-ceph-operator-1: ceph osd crush rm n4 --connect-timeout=10 " + rookConfFlag,
		"ovn-central-1: ovn-appctl -t /var/run/ovn/ovnnb_db.ctl cluster/kick OVN_Northbound d4",
		"ovn-central-1: ovn-appctl -t /var/run/ovn/ovnsb_db.ctl cluster/kick OVN_Southbound d4",
	} {
		if !slices.Contains(ceph.calls, want) {
			t.Errorf("missing call %q in %v", want, ceph.calls)
		}
	}
	purge := slices.Index(ceph.calls, "rook-ceph-operator-1: ceph osd purge 3 --yes-i-really-mean-it --connect-timeout=10 "+rookConfFlag)
	safe := slices.IndexFunc(ceph.calls, func(call string) bool { return strings.Contains(call, "safe-to-destroy") })
	if safe < 0 || purge < safe {
		t.Errorf("the OSD must be safe to destroy before the purge: %v", ceph.calls)
	}
	if !slices.Contains(local, "/usr/local/bin/k0s etcd leave --peer-address 10.0.0.4") {
		t.Errorf("etcd leave missing: %v", local)
	}
	if !slices.Contains(logs, "n4 drained; kube-system/ovn-central-4 tolerate the cordon and go with the Node") {
		t.Errorf("the pods that stay must be named: %v", logs)
	}

	ceph.calls, local, logs = nil, nil, nil
	if err := RemoveHost(ctx, env, "n4"); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if len(ceph.calls) != 0 || !slices.Equal(local, []string{"/usr/local/bin/k0s etcd member-list"}) {
		t.Fatalf("second run must only check etcd: ceph %v local %v", ceph.calls, local)
	}
}

// comesBackAfterEviction is the scheduler for a pod that tolerates the
// cordon: the eviction succeeds and the pod is back on the same Node at
// once.
var comesBackAfterEviction = interceptor.Funcs{SubResourceCreate: func(ctx context.Context, c client.Client, subResource string, obj client.Object, sub client.Object, opts ...client.SubResourceCreateOption) error {
	if pod, ok := obj.(*corev1.Pod); ok && subResource == "eviction" && toleratesCordon(*pod) {
		return nil
	}
	return c.SubResource(subResource).Create(ctx, obj, sub, opts...)
}}

func TestRemoveDrainEndsWithThePodsThatTolerateTheCordon(t *testing.T) {
	scheme, err := Scheme()
	if err != nil {
		t.Fatal(err)
	}
	node := removalNode("n4", "10.0.0.4", true)
	controller := removalPod("fabric-controller-1", fabricNamespace, "fabric-controller", "n4")
	controller.Spec.Tolerations = []corev1.Toleration{{Key: corev1.TaintNodeUnschedulable, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}}
	web := removalPod("web-1", "tenant-a", "web", "n4")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&node, controller, web).WithInterceptorFuncs(comesBackAfterEviction).Build()
	var logs []string
	env := RemoveEnv{Client: c, Interval: time.Millisecond, Log: func(line string) { logs = append(logs, line) }}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := drainTarget(ctx, env, targetOf("n4", nil, &node)); err != nil {
		t.Fatalf("drain: %v\nlogs %v", err, logs)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(web), &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Fatalf("web-1 must be evicted: %v", err)
	}
	if !slices.Contains(logs, "n4 drained; kube-system/fabric-controller-1 tolerate the cordon and go with the Node") {
		t.Fatalf("logs %v", logs)
	}
}

func TestRemoveHostRefusesBeforeChangingAnything(t *testing.T) {
	ctx := context.Background()
	scheme, err := Scheme()
	if err != nil {
		t.Fatal(err)
	}
	hosts, nodes := removalControllers(3, true)
	objects := []client.Object{}
	for i := range hosts {
		objects = append(objects, &hosts[i], &nodes[i])
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	env := RemoveEnv{Client: c, Exec: func(context.Context, string, string, string, []string) ([]byte, error) {
		return nil, fmt.Errorf("no exec")
	}, Interval: time.Millisecond, Log: func(string) {}}
	err = RemoveHost(ctx, env, "n3")
	var refused *RemovalRefusedError
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), "refusing to remove n3") || !strings.Contains(err.Error(), "leaves 2 controllers; 2 etcd members tolerate no failure") {
		t.Fatalf("err %v", err)
	}
	// n3 runs: the safe path is to join the replacement first.
	if !strings.Contains(err.Error(), "Join the replacement host first and wait for HEALTH_OK, then remove n3") || strings.Contains(err.Error(), "--dead") {
		t.Fatalf("a live host must be told to join the replacement first: %v", err)
	}
	var node corev1.Node
	if err := c.Get(ctx, client.ObjectKey{Name: "n3"}, &node); err != nil || node.Spec.Unschedulable {
		t.Fatalf("node changed: %v %v", node.Spec.Unschedulable, err)
	}
	var host platformv1.Host
	if err := c.Get(ctx, client.ObjectKey{Name: "n3"}, &host); err != nil || removing(host) {
		t.Fatalf("host marked: %v", err)
	}
}

const (
	undersizedCephStatusJSON = `{"health":{"status":"HEALTH_WARN"},"osdmap":{"num_up_osds":2},"pgmap":{"num_pgs":64,"misplaced_objects":0,"pgs_by_state":[{"state_name":"active+undersized+degraded","count":64}]}}`
	twoPoolsJSON             = `[{"pool_name":"bedrock-block","size":3,"min_size":2},{"pool_name":".mgr","size":3,"min_size":2}]`
)

// deadHostWorld is a cluster of n hosts n1..nN, each a controller, an OSD
// host and a Fabric master, whose last host is down: its Node is NotReady
// and its OSD down. The Rook operator pod that ran on it stays Terminating,
// as on a real NotReady Node.
type deadHostWorld struct {
	t       *testing.T
	ctx     context.Context
	c       client.Client
	ceph    *removalCeph
	dead    string
	deadMon string
	members map[string]string
	local   []string
	logs    []string
	// onDrop runs when the removal waits for the operator to drop the
	// host from the CephCluster.
	onDrop func()
	env    RemoveEnv
}

func newDeadHostWorld(t *testing.T, n int, listed bool) *deadHostWorld {
	t.Helper()
	ctx := context.Background()
	scheme, err := Scheme()
	if err != nil {
		t.Fatal(err)
	}
	w := &deadHostWorld{t: t, ctx: ctx, dead: fmt.Sprintf("n%d", n), deadMon: string(rune('a' + n - 1)), members: map[string]string{}}
	hosts, nodes := removalControllers(n, true)
	nodes[n-1] = removalNode(w.dead, fmt.Sprintf("10.0.0.%d", n), false)
	stuck := removalPod("rook-ceph-operator-0", storageNamespace, "rook-ceph-operator", w.dead)
	stuck.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	stuck.Finalizers = []string{"test/kubelet-gone"}
	objects := []client.Object{stuck, removalPod("rook-ceph-operator-1", storageNamespace, "rook-ceph-operator", "n1"), removalPod("ovn-central-1", fabricNamespace, ovnCentralDeployment, "n1"),
		removalDeployment(fmt.Sprintf("rook-ceph-osd-%d", n-1), "rook-ceph-osd", w.dead), removalDeployment("rook-ceph-operator", "rook-ceph-operator", "")}
	var storageNodes []any
	var endpoints, mapping []string
	mons := []string{}
	ceph := &removalCeph{tree: map[string][]crushOSD{}, host: w.dead, osd: n - 1}
	for i := range hosts {
		name, mon := hosts[i].Name, string(rune('a'+i))
		objects = append(objects, &hosts[i], &nodes[i], removalDeployment(rookMonApp+"-"+mon, rookMonApp, name))
		if name != w.dead || listed {
			storageNodes = append(storageNodes, map[string]any{"name": name})
		}
		endpoints = append(endpoints, fmt.Sprintf("%s=10.1.0.%d:6789", mon, i+1))
		mapping = append(mapping, fmt.Sprintf(`"%s":{"Name":"%s"}`, mon, name))
		mons = append(mons, mon)
		ceph.tree[name] = []crushOSD{{ID: i, Up: name != w.dead, Reweight: 1, CrushWeight: 0.1}}
		w.members[name] = fmt.Sprintf("https://10.0.0.%d:2380", i+1)
	}
	ceph.mons = mons
	objects = append(objects, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: storageNamespace, Name: rookMonEndpoints}, Data: map[string]string{
		"data": strings.Join(endpoints, ","), "mapping": `{"node":{` + strings.Join(mapping, ",") + `}}`,
	}})
	w.c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(&corev1.Node{}, &corev1.Pod{}).Build()
	cluster := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "ceph.rook.io/v1", "kind": "CephCluster", "metadata": map[string]any{"name": storageNamespace, "namespace": storageNamespace},
		"spec": map[string]any{"storage": map[string]any{"nodes": storageNodes}}}}
	if err := w.c.Create(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	w.ceph = ceph
	run := func(_ context.Context, name string, args ...string) (string, error) {
		w.local = append(w.local, name+" "+strings.Join(args, " "))
		if slices.Equal(args, []string{"etcd", "member-list"}) {
			raw, _ := json.Marshal(map[string]any{"members": w.members})
			return string(raw), nil
		}
		if len(args) == 4 && args[1] == "leave" && args[3] == fmt.Sprintf("10.0.0.%d", n) {
			delete(w.members, w.dead)
			return "", nil
		}
		return "", fmt.Errorf("unexpected %v", args)
	}
	log := func(line string) {
		w.logs = append(w.logs, line)
		switch {
		case line == "waiting for the Rook operator to stop":
			if err := w.c.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph-operator-1", Namespace: storageNamespace}}); client.IgnoreNotFound(err) != nil {
				t.Error(err)
			}
		case line == "waiting for the Rook operator to start":
			if err := w.c.Create(ctx, removalPod("rook-ceph-operator-1", storageNamespace, "rook-ceph-operator", "n1")); err != nil && !apierrors.IsAlreadyExists(err) {
				t.Error(err)
			}
			ceph.noConf = 2
		case strings.HasPrefix(line, "waiting for the operator to drop") && w.onDrop != nil:
			w.onDrop()
		}
	}
	w.env = RemoveEnv{Client: w.c, Exec: ceph.exec, Local: run, Interval: time.Millisecond, Log: log}
	return w
}

func (w *deadHostWorld) mustBeGone() {
	w.t.Helper()
	for _, obj := range []client.Object{&platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: w.dead}}, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: w.dead}}} {
		if err := w.c.Get(w.ctx, client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
			w.t.Errorf("%T %s still exists: %v", obj, obj.GetName(), err)
		}
	}
	if _, ok := w.members[w.dead]; ok {
		w.t.Errorf("etcd member %s still there", w.dead)
	}
	if _, ok := w.ceph.tree[w.dead]; ok {
		w.t.Errorf("CRUSH host %s still there", w.dead)
	}
	if slices.Contains(w.ceph.mons, w.deadMon) {
		w.t.Errorf("the monitor of %s is still in the monmap %v", w.dead, w.ceph.mons)
	}
}

func (w *deadHostWorld) mustNotChange() {
	w.t.Helper()
	var node corev1.Node
	if err := w.c.Get(w.ctx, client.ObjectKey{Name: w.dead}, &node); err != nil || node.Spec.Unschedulable {
		w.t.Fatalf("node changed: %v %v", node.Spec.Unschedulable, err)
	}
	var host platformv1.Host
	if err := w.c.Get(w.ctx, client.ObjectKey{Name: w.dead}, &host); err != nil || removing(host) {
		w.t.Fatalf("host marked: %v", err)
	}
}

// A dead host in a 3-host cluster: the replacement cannot join first (etcd
// refuses a member while one of 3 is down), so the refusal must say so and
// name --dead, with the pools on one line.
func TestRemoveHostRefusalOfADeadHostNamesDead(t *testing.T) {
	w := newDeadHostWorld(t, 3, false)
	w.ceph.status, w.ceph.pools = undersizedCephStatusJSON, twoPoolsJSON
	err := RemoveHost(w.ctx, w.env, "n3")
	var refused *RemovalRefusedError
	if !errors.As(err, &refused) {
		t.Fatalf("err %v, want a refusal", err)
	}
	want := []string{
		"etcd: removing n3 leaves 2 controllers; 2 etcd members tolerate no failure, a highly available control plane needs 3",
		"ceph: pools bedrock-block, .mgr have size 3, only 2 OSD hosts would remain; 3 copies do not fit on 2 hosts",
	}
	if !slices.Equal(refused.Problems, want) {
		t.Fatalf("problems %q, want %q", refused.Problems, want)
	}
	for _, text := range []string{
		"n3 is down. etcd does not add a member while one of 3 is down, so the replacement cannot join first.",
		"Make sure that n3 is powered off (or cut from every network). Then `bedrock node remove n3 --dead --confirm-powered-off` removes it and leaves the cluster degraded (2 controllers that tolerate no further failure; pools with fewer copies than storage.replicas) until the replacement joins. See docs/runbooks/remove-host.md",
	} {
		if !strings.Contains(err.Error(), text) {
			t.Errorf("refusal %q must say %q", err.Error(), text)
		}
	}
	w.mustNotChange()
}

// waitCephData decides from the live state: with fewer OSD hosts left than
// the pool size, the PGs can never be clean and safe-to-destroy never
// passes. Every PG active is enough.
func TestRemoveWaitCephDataAcceptsUndersizedActivePGs(t *testing.T) {
	w := newDeadHostWorld(t, 3, false)
	w.ceph.status, w.ceph.pools, w.ceph.neverSafe = undersizedCephStatusJSON, twoPoolsJSON, true
	w.ceph.tree["n3"][0].Reweight = 0
	ctx, cancel := context.WithTimeout(w.ctx, 5*time.Second)
	defer cancel()
	ceph, err := cephFacts(ctx, w.env)
	if err != nil {
		t.Fatal(err)
	}
	if err := waitCephData(ctx, w.env, targetOf("n3", nil, nil), ceph); err != nil {
		t.Fatalf("wait: %v\nlogs %v", err, w.logs)
	}
	if !slices.Contains(w.logs, "only 2 OSD hosts remain for pools of size 3: every PG is active; the pools stay undersized until the replacement joins") {
		t.Errorf("logs %v", w.logs)
	}
	// An undersized PG that is not active (below min_size) keeps it waiting.
	w.ceph.status = strings.Replace(undersizedCephStatusJSON, `"active+undersized+degraded","count":64`, `"active+undersized+degraded","count":60},{"state_name":"undersized+degraded+peered","count":4`, 1)
	short, stop := context.WithTimeout(w.ctx, 200*time.Millisecond)
	defer stop()
	if err := waitCephData(short, w.env, targetOf("n3", nil, nil), ceph); err == nil || !strings.Contains(err.Error(), "4 of 64 PGs are not active") {
		t.Fatalf("inactive PGs must keep the wait: %v", err)
	}
}

// A Rook operator pod that ran on the dead host stays Terminating while its
// Node is NotReady. The monitor step pauses the operator and must not wait
// for that pod for ever.
func TestRemoveHostOfADeadHostDoesNotWaitForItsTerminatingOperatorPod(t *testing.T) {
	w := newDeadHostWorld(t, 4, false)
	ctx, cancel := context.WithTimeout(w.ctx, 10*time.Second)
	defer cancel()
	if err := RemoveHost(ctx, w.env, "n4"); err != nil {
		t.Fatalf("remove: %v\nlogs %v", err, w.logs)
	}
	w.mustBeGone()
	if !slices.Equal(w.ceph.mons, []string{"a", "b", "c"}) {
		t.Errorf("monmap %v", w.ceph.mons)
	}
}

// Away from a controller there is no k0s: the member leaves through its
// EtcdMember object, and the object is deleted only after it left.
func TestRemoveEtcdMemberWithoutK0sAsksTheEtcdMemberToLeave(t *testing.T) {
	member := func(name string) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(etcdMemberGVK)
		obj.SetName(name)
		return obj
	}
	var asked []string
	c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(member("cp1"), member("cp2"), member("cp3")).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			current := obj.(*unstructured.Unstructured)
			if leave, _, _ := unstructured.NestedBool(current.Object, "spec", "leave"); leave {
				asked = append(asked, current.GetName())
				if err := unstructured.SetNestedSlice(current.Object, []any{map[string]any{"type": "Joined", "status": "False"}}, "status", "conditions"); err != nil {
					return err
				}
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	env := RemoveEnv{Client: c, Interval: time.Millisecond, Log: func(string) {}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := removeEtcdMember(ctx, env, removalTarget{Name: "cp3", Controller: true}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked, []string{"cp3"}) {
		t.Fatalf("asked to leave: %v", asked)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "cp3"}, member("cp3")); !apierrors.IsNotFound(err) {
		t.Fatalf("the EtcdMember must be gone: %v", err)
	}
}
