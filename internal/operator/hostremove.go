package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/k0s"
	"github.com/cloudyfolks-io/bedrock/internal/roles"
)

// HostRemovingAnnotation marks a Host that `bedrock node remove` is taking
// out of the cluster. The storage render drops such a host from the
// CephCluster, so Rook does not start its OSDs again.
const HostRemovingAnnotation = "bedrock.cloudyfolks.io/removing"

const (
	hostnameLabel          = "kubernetes.io/hostname"
	minHAControllers       = 3
	rookMonApp             = "rook-ceph-mon"
	rookMonEndpoints       = "rook-ceph-mon-endpoints"
	rookOperatorDeployment = "rook-ceph-operator"
	rookOSDPrefix          = "rook-ceph-osd-"
	rookOSDPrepareName     = "rook-ceph-osd-prepare-"
)

var (
	etcdMemberGVK  = schema.GroupVersionKind{Group: "etcd.k0sproject.io", Version: "v1beta1", Kind: "EtcdMember"}
	controlNodeGVK = schema.GroupVersionKind{Group: "autopilot.k0sproject.io", Version: "v1beta2", Kind: "ControlNode"}
	raftServerLine = regexp.MustCompile(`(?m)^\s*([0-9a-f]+) \(([0-9a-f]+) at (?:ssl|tcp):\[?([0-9A-Fa-f.:]+?)\]?:\d+\)`)
)

// LocalRun runs a command on the controller that runs `bedrock node remove`.
type LocalRun func(ctx context.Context, name string, args ...string) (string, error)

// RemoveEnv is what RemoveHost needs. Exec runs commands in pods, Local runs
// k0s on this controller.
type RemoveEnv struct {
	Client client.Client
	Exec   execFunc
	// Local is nil away from a controller: the etcd member then leaves
	// through its EtcdMember object.
	Local    LocalRun
	Interval time.Duration
	Log      func(string)
	// Dead says that the host is down and powered off (or cut from every
	// network). It accepts the degraded problems of the checks (fewer than
	// 3 controllers, pools with fewer OSD hosts than their size), which the
	// replacement then fixes. See removalGate.
	Dead bool
	// Program is the command that the hints name. Empty is bedrock.
	Program string
}

// NewRemoveEnv builds a RemoveEnv for a CLI that holds an admin rest.Config.
func NewRemoveEnv(config *rest.Config, c client.Client, local LocalRun, interval time.Duration, log func(string)) (RemoveEnv, error) {
	exec, err := podExec(config)
	if err != nil {
		return RemoveEnv{}, err
	}
	return RemoveEnv{Client: c, Exec: exec, Local: local, Interval: interval, Log: log}, nil
}

// removalTarget is what RemoveHost knows about the host it removes. It is
// read once at the start, so the later steps still know the roles and the
// address after the Node is gone.
type removalTarget struct {
	Name       string
	Host       *platformv1.Host
	Node       *corev1.Node
	Controller bool
	OSD        bool
	Master     bool
	Address    string
	CrushHost  string
}

func targetOf(name string, host *platformv1.Host, node *corev1.Node) removalTarget {
	t := removalTarget{Name: name, Host: host, Node: node, CrushHost: crushName(name)}
	if host != nil {
		t.Controller = platformv1.HostHasRole(*host, platformv1.RoleControlPlane)
		t.OSD = platformv1.HostHasRole(*host, platformv1.RoleCephOSD)
	}
	if node != nil {
		nodeRoles := roles.FromLabels(node.Labels)
		t.Controller = t.Controller || slices.Contains(nodeRoles, platformv1.RoleControlPlane)
		t.OSD = t.OSD || slices.Contains(nodeRoles, platformv1.RoleCephOSD)
		t.Master = node.Labels[roles.FabricRoleLabel] == "master"
		t.Address = internalIP(*node)
		if hostname := node.Labels[hostnameLabel]; hostname != "" {
			t.CrushHost = crushName(hostname)
		}
	}
	return t
}

// crushName is the CRUSH bucket name that Rook gives a host: the host name
// with dots replaced.
func crushName(hostname string) string {
	return strings.ReplaceAll(hostname, ".", "-")
}

func internalIP(node corev1.Node) string {
	for _, address := range node.Status.Addresses {
		if address.Type == corev1.NodeInternalIP {
			return address.Address
		}
	}
	return ""
}

// cephPool is one pool of `ceph osd pool ls detail`.
type cephPool struct {
	Name    string `json:"pool_name"`
	Size    int    `json:"size"`
	MinSize int    `json:"min_size"`
	Rule    int    `json:"crush_rule"`
	// Class is the device class of the CRUSH rule, "" for all devices.
	Class string `json:"-"`
}

// crushOSD is an OSD of `ceph osd tree`.
type crushOSD struct {
	ID       int
	Host     string
	Up       bool
	Reweight float64
	// CrushWeight is the weight of the OSD in its CRUSH host bucket.
	CrushWeight float64
	Class       string
}

type crushTree struct {
	Hosts map[string][]crushOSD
}

func (t crushTree) osds(host string) []crushOSD {
	return t.Hosts[host]
}

// dataHosts lists the CRUSH hosts with at least one OSD that is up and in,
// apart from the target.
func (t crushTree) dataHosts(except string) []string {
	var out []string
	for name, osds := range t.Hosts {
		if name == except {
			continue
		}
		if slices.ContainsFunc(osds, func(osd crushOSD) bool { return osd.Up && osd.Reweight > 0 }) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// ofClass is the tree with only the OSDs of a device class, "" for all.
func (t crushTree) ofClass(class string) crushTree {
	if class == "" {
		return t
	}
	out := crushTree{Hosts: map[string][]crushOSD{}}
	for host, osds := range t.Hosts {
		out.Hosts[host] = slices.DeleteFunc(slices.Clone(osds), func(osd crushOSD) bool { return osd.Class != class })
	}
	return out
}

// mixedClasses says whether a device class can have fewer hosts than all.
func (t crushTree) mixedClasses() bool {
	classes := map[string]bool{}
	for _, osds := range t.Hosts {
		for _, osd := range osds {
			classes[osd.Class] = true
		}
	}
	return len(classes) > 1
}

// inHosts lists the CRUSH hosts with at least one OSD that is in, up or
// not, apart from the target: the hosts CRUSH can place copies on.
func (t crushTree) inHosts(except string) []string {
	var out []string
	for name, osds := range t.Hosts {
		if name != except && slices.ContainsFunc(osds, func(osd crushOSD) bool { return osd.Reweight > 0 }) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

func parseCrushTree(data []byte) (crushTree, error) {
	var tree struct {
		Nodes []struct {
			ID          int     `json:"id"`
			Name        string  `json:"name"`
			Class       string  `json:"device_class"`
			Type        string  `json:"type"`
			Children    []int   `json:"children"`
			Status      string  `json:"status"`
			Reweight    float64 `json:"reweight"`
			CrushWeight float64 `json:"crush_weight"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(data, &tree); err != nil {
		return crushTree{}, fmt.Errorf("parse ceph osd tree: %w", err)
	}
	osds := map[int]crushOSD{}
	for _, node := range tree.Nodes {
		if node.Type == "osd" {
			osds[node.ID] = crushOSD{ID: node.ID, Up: node.Status == "up", Reweight: node.Reweight, CrushWeight: node.CrushWeight, Class: node.Class}
		}
	}
	out := crushTree{Hosts: map[string][]crushOSD{}}
	for _, node := range tree.Nodes {
		if node.Type != "host" {
			continue
		}
		list := []crushOSD{}
		for _, child := range node.Children {
			if osd, ok := osds[child]; ok {
				osd.Host = node.Name
				list = append(list, osd)
			}
		}
		slices.SortFunc(list, func(a, b crushOSD) int { return a.ID - b.ID })
		out.Hosts[node.Name] = list
	}
	return out, nil
}

func parsePools(data []byte) ([]cephPool, error) {
	var pools []cephPool
	if err := json.Unmarshal(data, &pools); err != nil {
		return nil, fmt.Errorf("parse ceph osd pool ls detail: %w", err)
	}
	return pools, nil
}

// withClasses sets the device class of each pool from the CRUSH rules.
func withClasses(pools []cephPool, rules []byte) ([]cephPool, error) {
	classes, err := ruleClasses(rules)
	if err != nil {
		return nil, err
	}
	out := slices.Clone(pools)
	for i := range out {
		out[i].Class = classes[out[i].Rule]
	}
	return out, nil
}

// tooSmall is the first pool that has more copies than hosts of its device
// class are left without the host.
func tooSmall(tree crushTree, without string, pools []cephPool) (left, size int, short bool) {
	for _, pool := range pools {
		if left := len(tree.ofClass(pool.Class).inHosts(without)); left < pool.Size {
			return left, pool.Size, true
		}
	}
	return 0, 0, false
}

// cephRemovalFacts is the Ceph state the removal gate needs. A nil value
// means the cluster has no Ceph.
type cephRemovalFacts struct {
	Report cephReport
	Tree   crushTree
	Pools  []cephPool
}

type removalFacts struct {
	Target removalTarget
	Hosts  []platformv1.Host
	Nodes  []corev1.Node
	Ceph   *cephRemovalFacts
}

// removalProblems lists why the target cannot be removed now: the hard
// problems first, then the degraded ones (see removalGate).
func removalProblems(f removalFacts) []string {
	hard, degraded := removalGate(f)
	return append(hard, degraded...)
}

// removalGate lists why the target cannot be removed now. A hard problem
// would stop etcd or the Ceph I/O, or lose data: it always refuses. A
// degraded problem leaves the cluster running with less redundancy than a
// single further failure needs: fewer than 3 controllers, or pools with
// fewer copies than their size. --dead accepts the degraded problems for a
// host that is down.
func removalGate(f removalFacts) (hard, degraded []string) {
	hard, degraded = etcdRemovalProblems(f)
	if f.Ceph != nil {
		cephHard, cephDegraded := cephRemovalProblems(f.Target, *f.Ceph)
		hard = append(hard, cephHard...)
		degraded = append(degraded, cephDegraded...)
	}
	return hard, degraded
}

func etcdRemovalProblems(f removalFacts) (hard, degraded []string) {
	if !f.Target.Controller {
		return nil, nil
	}
	controllers := hostsWithRole(f.Hosts, platformv1.RoleControlPlane)
	if !slices.ContainsFunc(controllers, func(h platformv1.Host) bool { return h.Name == f.Target.Name }) {
		controllers = append(controllers, platformv1.Host{})
	}
	left := len(controllers) - 1
	switch {
	case left < 1:
		return []string{fmt.Sprintf("etcd: %s is the only controller; the cluster cannot run without it. Join another controller first", f.Target.Name)}, nil
	case len(controllers) >= minHAControllers && left < minHAControllers:
		degraded = append(degraded, fmt.Sprintf("etcd: removing %s leaves %d controllers; %d etcd members tolerate no failure, a highly available control plane needs %d", f.Target.Name, left, left, minHAControllers))
	}
	for _, host := range controllers {
		if host.Name == "" || host.Name == f.Target.Name {
			continue
		}
		node, ok := findNode(f.Nodes, host.Name)
		switch {
		case !ok || !nodeReady(node):
			hard = append(hard, fmt.Sprintf("etcd: the controller %s is not Ready. Bring it back to Ready first", host.Name))
		case !hostChecks(host).EtcdHealthy:
			hard = append(hard, fmt.Sprintf("etcd: the controller %s reports etcd as unhealthy. Repair its etcd member first (see docs/runbooks/replace-etcd-member.md)", host.Name))
		}
	}
	return hard, degraded
}

func cephRemovalProblems(target removalTarget, ceph cephRemovalFacts) (hard, degraded []string) {
	osds := ceph.Tree.osds(target.CrushHost)
	if len(osds) == 0 && !target.OSD {
		return nil, nil
	}
	for _, class := range poolClasses(ceph.Pools) {
		of := ""
		if class != "" {
			of = " of the device class " + class
		}
		left := len(ceph.Tree.ofClass(class).dataHosts(target.CrushHost))
		var stopped, undersized []cephPool
		for _, pool := range ceph.Pools {
			switch {
			case pool.Class != class:
			case left < pool.MinSize:
				stopped = append(stopped, pool)
			case left < pool.Size:
				undersized = append(undersized, pool)
			}
		}
		for _, group := range poolsBy(stopped, func(pool cephPool) int { return pool.MinSize }) {
			hard = append(hard, fmt.Sprintf("ceph: %s %d hosts for min_size, only %d OSD hosts%s would remain; I/O would stop. Add an OSD host first", poolNames(group.names, "needs", "need"), group.value, left, of))
		}
		for _, group := range poolsBy(undersized, func(pool cephPool) int { return pool.Size }) {
			degraded = append(degraded, fmt.Sprintf("ceph: %s size %d, only %d OSD hosts%s would remain; %d copies do not fit on %d hosts", poolNames(group.names, "has", "have"), group.value, left, of, group.value, left))
		}
	}
	dead := len(osds) > 0 && !slices.ContainsFunc(osds, func(osd crushOSD) bool { return osd.Up })
	switch {
	case dead && ceph.Report.ActivePGs != ceph.Report.PGs:
		hard = append(hard, fmt.Sprintf("ceph: %d of %d PGs are not active. Wait until Ceph has recovered them", ceph.Report.PGs-ceph.Report.ActivePGs, ceph.Report.PGs))
	case !dead && ceph.Report.CleanPGs != ceph.Report.PGs:
		if problem := cephPGProblem(ceph.Report); problem != "" {
			hard = append(hard, problem+". Wait until every PG is active+clean")
		}
	}
	return hard, degraded
}

// poolClasses lists the device classes of the pools, in the order they first
// come.
func poolClasses(pools []cephPool) []string {
	var classes []string
	for _, pool := range pools {
		if !slices.Contains(classes, pool.Class) {
			classes = append(classes, pool.Class)
		}
	}
	return classes
}

type poolGroup struct {
	value int
	names []string
}

// poolsBy groups the pools by a value, in the order the values first come.
func poolsBy(pools []cephPool, value func(cephPool) int) []poolGroup {
	var groups []poolGroup
	for _, pool := range pools {
		i := slices.IndexFunc(groups, func(g poolGroup) bool { return g.value == value(pool) })
		if i < 0 {
			groups = append(groups, poolGroup{value: value(pool)})
			i = len(groups) - 1
		}
		groups[i].names = append(groups[i].names, pool.Name)
	}
	return groups
}

// poolNames is "pool a has" for one pool and "pools a, b have" for more.
func poolNames(names []string, one, many string) string {
	if len(names) == 1 {
		return fmt.Sprintf("pool %s %s", names[0], one)
	}
	return fmt.Sprintf("pools %s %s", strings.Join(names, ", "), many)
}

// targetDown is true when the target's Node is not Ready or gone and none of
// its OSDs is up.
func targetDown(target removalTarget, ceph *cephRemovalFacts) bool {
	if target.Node != nil && nodeReady(*target.Node) {
		return false
	}
	if ceph == nil {
		return true
	}
	return !slices.ContainsFunc(ceph.Tree.osds(target.CrushHost), func(osd crushOSD) bool { return osd.Up })
}

// removalHints says what to do about the degraded problems: for a live host
// join the replacement first; for a host that is down, why that does not
// work and what --dead does.
func removalHints(program string, target removalTarget, down bool, hard, degraded []string) []string {
	if len(degraded) == 0 {
		return nil
	}
	etcd := slices.ContainsFunc(degraded, func(p string) bool { return strings.HasPrefix(p, "etcd: ") })
	pools := slices.ContainsFunc(degraded, func(p string) bool { return strings.HasPrefix(p, "ceph: ") })
	if !down {
		hint := fmt.Sprintf("Join the replacement host first and wait for HEALTH_OK, then remove %s. See docs/runbooks/remove-host.md", target.Name)
		if pools && !etcd {
			hint = fmt.Sprintf("Join the replacement host first and wait for HEALTH_OK, then remove %s, or lower storage.replicas. See docs/runbooks/remove-host.md", target.Name)
		}
		return []string{hint}
	}
	var hints []string
	if etcd {
		hints = append(hints, fmt.Sprintf("%s is down. etcd does not add a member while one of %d is down, so the replacement cannot join first.", target.Name, minHAControllers))
	} else {
		hints = append(hints, fmt.Sprintf("%s is down. Join the replacement host first and wait for HEALTH_OK, then remove %s.", target.Name, target.Name))
	}
	var parts []string
	if etcd {
		parts = append(parts, fmt.Sprintf("%d controllers that tolerate no further failure", minHAControllers-1))
	}
	if pools {
		parts = append(parts, "pools with fewer copies than storage.replicas")
	}
	hints = append(hints, fmt.Sprintf("Make sure that %s is powered off (or cut from every network). Then `%s node remove %s --dead --confirm-powered-off` removes it and leaves the cluster degraded (%s) until the replacement joins. See docs/runbooks/remove-host.md", target.Name, program, target.Name, strings.Join(parts, "; ")))
	if len(hard) > 0 {
		hints = append(hints, "--dead does not lift the other problems above.")
	}
	return hints
}

// RemovalRefusedError is the refusal of the safety checks. RemoveHost changed
// nothing; each problem, or else the hints, say what to fix.
type RemovalRefusedError struct {
	Host     string
	Problems []string
	Hints    []string
}

func (e *RemovalRefusedError) Error() string {
	out := fmt.Sprintf("refusing to remove %s:\n  %s", e.Host, strings.Join(e.Problems, "\n  "))
	for _, hint := range e.Hints {
		out += "\n" + hint
	}
	return out
}

// RemovalIncompleteError is a step that failed after the removal started.
// Running RemoveHost again continues at that step.
type RemovalIncompleteError struct {
	Host string
	Step string
	Err  error
}

func (e *RemovalIncompleteError) Error() string {
	return fmt.Sprintf("%s: %s: %v", e.Host, e.Step, e.Err)
}

func (e *RemovalIncompleteError) Unwrap() error { return e.Err }

// RemoveHost takes the host name out of the cluster. Every step checks the
// live state first, so a second run continues where the first one stopped.
// A refusal is a *RemovalRefusedError, a step that fails after the start a
// *RemovalIncompleteError.
func RemoveHost(ctx context.Context, env RemoveEnv, name string) error {
	host, node, err := readTarget(ctx, env.Client, name)
	if err != nil {
		return err
	}
	target := targetOf(name, host, node)
	if host == nil && node == nil {
		env.Log(fmt.Sprintf("%s has no Host and no Node", name))
		if err := removeEtcdMember(ctx, env, target); err != nil {
			return &RemovalIncompleteError{Host: name, Step: "etcd member", Err: err}
		}
		return nil
	}
	ceph, err := cephFacts(ctx, env)
	if err != nil {
		return err
	}
	if host == nil || host.Annotations[HostRemovingAnnotation] == "" {
		hosts, nodes, err := hostsAndNodes(ctx, env.Client)
		if err != nil {
			return err
		}
		hard, degraded := removalGate(removalFacts{Target: target, Hosts: hosts, Nodes: nodes, Ceph: ceph})
		if env.Dead && node != nil && nodeReady(*node) {
			// A live host has the safe path: join the replacement first.
			problems := append([]string{fmt.Sprintf("--dead: %s is Ready; --dead is only for a host that is down. Join the replacement host first and wait for HEALTH_OK, then remove %s without --dead", name, name)}, hard...)
			return &RemovalRefusedError{Host: name, Problems: append(problems, degraded...)}
		}
		if len(hard) > 0 || (len(degraded) > 0 && !env.Dead) {
			return &RemovalRefusedError{Host: name, Problems: append(hard, degraded...), Hints: removalHints(cmpOr(env.Program, "bedrock"), target, targetDown(target, ceph), hard, degraded)}
		}
		for _, problem := range degraded {
			env.Log("warning: " + problem)
		}
		if err := markRemoving(ctx, env.Client, host); err != nil {
			return err
		}
		if len(degraded) > 0 {
			env.Log(fmt.Sprintf("%s: checks passed with --dead, removal started; the cluster stays degraded until the replacement joins", name))
		} else {
			env.Log(fmt.Sprintf("%s: checks passed, removal started", name))
		}
	} else {
		env.Log(fmt.Sprintf("%s: resuming the removal", name))
	}
	steps := []struct {
		label string
		run   func() error
	}{
		{"cordon", func() error { return cordon(ctx, env, target) }},
		{"ceph osd out", func() error { return cephOut(ctx, env, target, ceph) }},
		{"ceph data", func() error { return waitCephData(ctx, env, target, ceph) }},
		{"ceph osd purge", func() error { return purgeOSDs(ctx, env, target, ceph) }},
		{"drain", func() error { return drainTarget(ctx, env, target) }},
		{"ceph mon", func() error { return moveMon(ctx, env, target) }},
		{"ceph crush host", func() error { return removeCrushHost(ctx, env, target, ceph) }},
		{"stop", func() error { return waitStopped(ctx, env, target) }},
		{"etcd member", func() error { return removeEtcdMember(ctx, env, target) }},
		{"ovn raft member", func() error { return kickRaftMember(ctx, env, target) }},
		{"fence blocklist", func() error { return liftFenceBlocklist(ctx, env, target) }},
		{"node", func() error { return deleteNode(ctx, env, target) }},
		{"host", func() error { return deleteHostObjects(ctx, env, target) }},
	}
	for _, step := range steps {
		if err := step.run(); err != nil {
			return &RemovalIncompleteError{Host: name, Step: step.label, Err: err}
		}
	}
	env.Log(fmt.Sprintf("%s removed. Before you reuse the machine run `bedrock reset --yes` on it and wipe its OSD disks", name))
	if state := degradedState(ctx, env, target, ceph); len(state) > 0 {
		env.Log(fmt.Sprintf("The cluster is degraded: %s. Join the replacement host now (see docs/runbooks/remove-host.md)", strings.Join(state, "; ")))
	}
	return nil
}

// degradedState reads from the live state what a removal with --dead left
// degraded: 2 controllers, or fewer OSD hosts than the size of a pool. A
// failed read leaves its part out: the removal itself is done.
func degradedState(ctx context.Context, env RemoveEnv, target removalTarget, ceph *cephRemovalFacts) []string {
	var state []string
	if target.Controller {
		var hosts platformv1.HostList
		if err := env.Client.List(ctx, &hosts); err == nil {
			left := slices.DeleteFunc(hostsWithRole(hosts.Items, platformv1.RoleControlPlane), func(h platformv1.Host) bool { return h.Name == target.Name })
			if len(left) == minHAControllers-1 {
				state = append(state, fmt.Sprintf("%d controllers, which tolerate no further failure", len(left)))
			}
		}
	}
	if ceph == nil {
		return state
	}
	tree, err := readCrushTree(ctx, env)
	if err != nil {
		return state
	}
	pools, err := classedPools(ctx, env, tree)
	if err != nil {
		return state
	}
	if left, size, short := tooSmall(tree, target.CrushHost, pools); short {
		state = append(state, fmt.Sprintf("%d OSD hosts for pools of size %d, so the pools keep fewer copies than storage.replicas", left, size))
	}
	return state
}

func readTarget(ctx context.Context, c client.Client, name string) (*platformv1.Host, *corev1.Node, error) {
	var host platformv1.Host
	var node corev1.Node
	hostErr := c.Get(ctx, client.ObjectKey{Name: name}, &host)
	nodeErr := c.Get(ctx, client.ObjectKey{Name: name}, &node)
	if err := errors.Join(client.IgnoreNotFound(hostErr), client.IgnoreNotFound(nodeErr)); err != nil {
		return nil, nil, err
	}
	var hostPtr *platformv1.Host
	var nodePtr *corev1.Node
	if hostErr == nil {
		hostPtr = &host
	}
	if nodeErr == nil {
		nodePtr = &node
	}
	return hostPtr, nodePtr, nil
}

func markRemoving(ctx context.Context, c client.Client, host *platformv1.Host) error {
	if host == nil {
		return nil
	}
	patched := host.DeepCopy()
	if patched.Annotations == nil {
		patched.Annotations = map[string]string{}
	}
	patched.Annotations[HostRemovingAnnotation] = time.Now().UTC().Format(time.RFC3339)
	if err := c.Patch(ctx, patched, client.MergeFrom(host)); err != nil {
		return err
	}
	*host = *patched
	return nil
}

func removing(host platformv1.Host) bool {
	return host.Annotations[HostRemovingAnnotation] != ""
}

func cephFacts(ctx context.Context, env RemoveEnv) (*cephRemovalFacts, error) {
	report, err := readCeph(ctx, env.Client, env.Exec)
	if err != nil {
		return nil, fmt.Errorf("ceph status: %w", err)
	}
	if report.Skipped {
		return nil, nil
	}
	tree, err := readCrushTree(ctx, env)
	if err != nil {
		return nil, err
	}
	pools, err := classedPools(ctx, env, tree)
	if err != nil {
		return nil, err
	}
	return &cephRemovalFacts{Report: report, Tree: tree, Pools: pools}, nil
}

func readCephPools(ctx context.Context, env RemoveEnv) ([]cephPool, error) {
	raw, err := cephRun(ctx, env, "osd", "pool", "ls", "detail", "--format", "json")
	if err != nil {
		return nil, err
	}
	return parsePools(raw)
}

// classedPools reads the pools and, when the OSDs have more than one device
// class, the class of each pool.
func classedPools(ctx context.Context, env RemoveEnv, tree crushTree) ([]cephPool, error) {
	pools, err := readCephPools(ctx, env)
	if err != nil || !tree.mixedClasses() {
		return pools, err
	}
	rules, err := cephRun(ctx, env, "osd", "crush", "rule", "dump", "--format", "json")
	if err != nil {
		return nil, err
	}
	return withClasses(pools, rules)
}

func readCrushTree(ctx context.Context, env RemoveEnv) (crushTree, error) {
	raw, err := cephRun(ctx, env, "osd", "tree", "--format", "json")
	if err != nil {
		return crushTree{}, err
	}
	return parseCrushTree(raw)
}

func cephRun(ctx context.Context, env RemoveEnv, args ...string) ([]byte, error) {
	pod, err := rookOperatorPod(ctx, env.Client)
	if err != nil {
		return nil, err
	}
	command := append(append([]string{"ceph"}, args...), "--connect-timeout=10", rookConfFlag)
	return env.Exec(ctx, storageNamespace, pod, rookOperatorContainer, command)
}

// poll runs check until it reports done, logging each new message once.
func poll(ctx context.Context, env RemoveEnv, check func() (bool, string, error)) error {
	interval := env.Interval
	if interval <= 0 {
		interval = 10 * time.Second
	}
	last := ""
	for {
		done, message, err := check()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		if message != last {
			env.Log(message)
			last = message
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %w", message, ctx.Err())
		case <-time.After(interval):
		}
	}
}

func cordon(ctx context.Context, env RemoveEnv, target removalTarget) error {
	if target.Node == nil {
		return nil
	}
	err := setUnschedulable(ctx, env.Client, target.Name, true)
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func osdIDs(osds []crushOSD) []string {
	ids := make([]string, 0, len(osds))
	for _, osd := range osds {
		ids = append(ids, strconv.Itoa(osd.ID))
	}
	return ids
}

func cephOut(ctx context.Context, env RemoveEnv, target removalTarget, ceph *cephRemovalFacts) error {
	if ceph == nil {
		return nil
	}
	if err := waitStorageRendered(ctx, env, target); err != nil {
		return err
	}
	tree, err := readCrushTree(ctx, env)
	if err != nil {
		return err
	}
	// An OSD that is only out keeps its CRUSH weight, so its host bucket
	// keeps its weight too. CRUSH then still picks the host first and
	// retries for another one; with a light host among the rest it gave up
	// for some PGs, which stayed active+clean+remapped with two copies and
	// the removal waited for ever. A CRUSH weight of 0 takes the host out of
	// the choice.
	for _, osd := range tree.osds(target.CrushHost) {
		if osd.CrushWeight > 0 {
			env.Log(fmt.Sprintf("setting the CRUSH weight of osd.%d to 0", osd.ID))
			if _, err := cephRun(ctx, env, "osd", "crush", "reweight", fmt.Sprintf("osd.%d", osd.ID), "0"); err != nil {
				return err
			}
		}
	}
	var in []crushOSD
	for _, osd := range tree.osds(target.CrushHost) {
		if osd.Reweight > 0 {
			in = append(in, osd)
		}
	}
	if len(in) == 0 {
		return nil
	}
	env.Log(fmt.Sprintf("marking OSDs %s out", strings.Join(osdIDs(in), ", ")))
	_, err = cephRun(ctx, env, append([]string{"osd", "out"}, osdIDs(in)...)...)
	return err
}

// waitStorageRendered waits until the CephCluster no longer lists the host,
// so Rook does not start the OSDs again after they are purged.
func waitStorageRendered(ctx context.Context, env RemoveEnv, target removalTarget) error {
	return poll(ctx, env, func() (bool, string, error) {
		var cluster unstructured.Unstructured
		cluster.SetGroupVersionKind(cephClusterGVK)
		err := env.Client.Get(ctx, client.ObjectKey{Namespace: storageNamespace, Name: storageNamespace}, &cluster)
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return true, "", nil
		}
		if err != nil {
			return false, "", err
		}
		nodes, _, _ := unstructured.NestedSlice(cluster.Object, "spec", "storage", "nodes")
		listed := slices.ContainsFunc(nodes, func(item any) bool {
			entry, _ := item.(map[string]any)
			return entry["name"] == target.Name
		})
		return !listed, fmt.Sprintf("waiting for the operator to drop %s from the CephCluster", target.Name), nil
	})
}

// waitCephData waits until the OSDs of the target can go. It decides from
// the live state, so a resumed run does the same as the first: while the
// other hosts can hold every copy, it waits until the OSDs are safe to
// destroy and every PG is active+clean. When fewer OSD hosts remain than the
// size of a pool (a removal with --dead), the PGs can never be
// clean again before the replacement joins: it waits only until every PG is
// active, so none is below min_size, and the OSDs that still run are ok to
// stop.
func waitCephData(ctx context.Context, env RemoveEnv, target removalTarget, ceph *cephRemovalFacts) error {
	if ceph == nil {
		return nil
	}
	undersized := ""
	err := poll(ctx, env, func() (bool, string, error) {
		tree, err := readCrushTree(ctx, env)
		if err != nil {
			return false, "", err
		}
		osds := tree.osds(target.CrushHost)
		if len(osds) == 0 {
			return true, "", nil
		}
		pools, err := classedPools(ctx, env, tree)
		if err != nil {
			return false, "", err
		}
		if left, size, short := tooSmall(tree, target.CrushHost, pools); short {
			undersized = fmt.Sprintf("only %d OSD hosts remain for pools of size %d", left, size)
			return waitActive(ctx, env, osds, undersized)
		}
		undersized = ""
		if _, err := cephRun(ctx, env, append([]string{"osd", "safe-to-destroy"}, osdIDs(osds)...)...); err != nil {
			return false, fmt.Sprintf("waiting for Ceph to move the data off OSDs %s", strings.Join(osdIDs(osds), ", ")), nil
		}
		report, err := readCeph(ctx, env.Client, env.Exec)
		if err != nil {
			return false, "", err
		}
		if problem := cmpOr(cephPGProblem(report), cephMisplacedProblem(report)); problem != "" {
			return false, "waiting for the rebalance: " + problem, nil
		}
		return true, "", nil
	})
	if err == nil && undersized != "" {
		env.Log(undersized + ": every PG is active; the pools stay undersized until the replacement joins")
	}
	return err
}

// waitActive is the wait of waitCephData when the PGs cannot be clean.
func waitActive(ctx context.Context, env RemoveEnv, osds []crushOSD, why string) (bool, string, error) {
	report, err := readCeph(ctx, env.Client, env.Exec)
	if err != nil {
		return false, "", err
	}
	if report.ActivePGs != report.PGs {
		return false, fmt.Sprintf("waiting until every PG is active (%s): %d of %d PGs are not active", why, report.PGs-report.ActivePGs, report.PGs), nil
	}
	var up []crushOSD
	for _, osd := range osds {
		if osd.Up {
			up = append(up, osd)
		}
	}
	if len(up) > 0 {
		if _, err := cephRun(ctx, env, append([]string{"osd", "ok-to-stop"}, osdIDs(up)...)...); err != nil {
			return false, fmt.Sprintf("waiting until OSDs %s are ok to stop (%s)", strings.Join(osdIDs(up), ", "), why), nil
		}
	}
	return true, "", nil
}

func cmpOr(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func purgeOSDs(ctx context.Context, env RemoveEnv, target removalTarget, ceph *cephRemovalFacts) error {
	if ceph == nil {
		return nil
	}
	tree, err := readCrushTree(ctx, env)
	if err != nil {
		return err
	}
	for _, osd := range tree.osds(target.CrushHost) {
		id := strconv.Itoa(osd.ID)
		if err := scaleDeployment(ctx, env.Client, storageNamespace, rookOSDPrefix+id, 0); err != nil {
			return err
		}
		// The OSD pod takes some seconds to stop after the scale-down, and
		// ceph osd purge refuses an OSD that is not down yet (EBUSY): mark
		// it down and try again until the daemon is gone.
		env.Log("purging osd." + id)
		if err := poll(ctx, env, func() (bool, string, error) {
			if _, err := cephRun(ctx, env, "osd", "down", id); err != nil {
				return false, "", err
			}
			_, err := cephRun(ctx, env, "osd", "purge", id, "--yes-i-really-mean-it")
			if err != nil && strings.Contains(err.Error(), "is not `down`") {
				return false, fmt.Sprintf("waiting for osd.%s to stop", id), nil
			}
			return err == nil, "", err
		}); err != nil {
			return err
		}
	}
	var deployments appsv1.DeploymentList
	if err := env.Client.List(ctx, &deployments, client.InNamespace(storageNamespace), client.MatchingLabels{"app": "rook-ceph-osd"}); err != nil {
		return err
	}
	for _, deployment := range deployments.Items {
		if deployment.Spec.Template.Spec.NodeSelector[hostnameLabel] != target.Name && deployment.Labels["topology-location-host"] != target.CrushHost {
			continue
		}
		if err := client.IgnoreNotFound(env.Client.Delete(ctx, &deployment)); err != nil {
			return err
		}
	}
	job := &batchv1.Job{}
	job.Namespace, job.Name = storageNamespace, rookOSDPrepareName+target.Name
	return client.IgnoreNotFound(env.Client.Delete(ctx, job, client.PropagationPolicy("Background")))
}

func scaleDeployment(ctx context.Context, c client.Client, namespace, name string, replicas int32) error {
	var deployment appsv1.Deployment
	err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &deployment)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if deployment.Spec.Replicas != nil && *deployment.Spec.Replicas == replicas {
		return nil
	}
	patched := deployment.DeepCopy()
	patched.Spec.Replicas = &replicas
	return c.Patch(ctx, patched, client.MergeFrom(&deployment))
}

func drainTarget(ctx context.Context, env RemoveEnv, target removalTarget) error {
	var node corev1.Node
	err := env.Client.Get(ctx, client.ObjectKey{Name: target.Name}, &node)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !nodeReady(node) {
		env.Log(fmt.Sprintf("%s is not Ready: skipping the drain, its pods go when the Node is deleted", target.Name))
		return nil
	}
	err = poll(ctx, env, func() (bool, string, error) {
		left, err := drainNode(ctx, env.Client, target.Name)
		if err != nil {
			return false, "", err
		}
		return len(left) == 0, fmt.Sprintf("draining %s: %s", target.Name, strings.Join(left, ", ")), nil
	})
	if err != nil {
		return err
	}
	// The pods that tolerate the cordon stay on the host: they stop with
	// k0s, and the pod garbage collector deletes them once the Node is
	// deleted; their controllers start them elsewhere. No step waits for
	// them (the raft member is kicked through an ovn-central pod of
	// another master).
	var pods corev1.PodList
	if err := env.Client.List(ctx, &pods); err != nil {
		return err
	}
	var staying []corev1.Pod
	for _, pod := range pods.Items {
		if pod.Spec.NodeName == target.Name && !daemonSetPod(pod) && !mirrorPod(pod) && !finishedPod(pod) && toleratesCordon(pod) {
			staying = append(staying, pod)
		}
	}
	if len(staying) > 0 {
		env.Log(fmt.Sprintf("%s drained; %s tolerate the cordon and go with the Node", target.Name, strings.Join(qualifiedNames(staying), ", ")))
	}
	return nil
}

func monsOn(ctx context.Context, c client.Client, target removalTarget) ([]appsv1.Deployment, error) {
	var deployments appsv1.DeploymentList
	if err := c.List(ctx, &deployments, client.InNamespace(storageNamespace), client.MatchingLabels{"app": rookMonApp}); err != nil {
		return nil, err
	}
	var out []appsv1.Deployment
	for _, deployment := range deployments.Items {
		selector := deployment.Spec.Template.Spec.NodeSelector[hostnameLabel]
		if selector == target.Name || (target.Node != nil && selector == target.Node.Labels[hostnameLabel]) {
			out = append(out, deployment)
		}
	}
	return out, nil
}

// moveMon takes the monitors of the host out of the cluster the way Rook
// documents it: stop the monitor, remove it from the monmap, pause the Rook
// operator, delete the monitor's Deployment and Service and its entry in
// rook-ceph-mon-endpoints, and start the operator again. Rook's own
// failover could not be relied on: in the lab its orchestration re-created
// the stopped monitor and then kept refusing to restart a healthy one
// ("not enough monitors would be available") for 17 minutes without ever
// failing over. Then it waits until every monitor left is in quorum and,
// when there are hosts enough, until Rook has started the replacement on
// another host. Every step can run again after an interruption.
func moveMon(ctx context.Context, env RemoveEnv, target removalTarget) error {
	mons, err := monsOn(ctx, env.Client, target)
	if err != nil {
		return err
	}
	// A removal that stopped while the operator was paused resumes here.
	if err := startRookOperator(ctx, env); err != nil {
		return err
	}
	for _, mon := range mons {
		id := strings.TrimPrefix(mon.Name, rookMonApp+"-")
		env.Log(fmt.Sprintf("removing the Ceph monitor %s of %s", id, target.Name))
		if err := scaleDeployment(ctx, env.Client, storageNamespace, mon.Name, 0); err != nil {
			return err
		}
		names, _, err := monQuorum(ctx, env)
		if err != nil {
			return err
		}
		if slices.Contains(names, id) {
			if _, err := cephRun(ctx, env, "mon", "remove", id); err != nil {
				return err
			}
		}
		if err := stopRookOperator(ctx, env, target); err != nil {
			return err
		}
		if err := forgetMon(ctx, env.Client, id); err != nil {
			return err
		}
		if err := startRookOperator(ctx, env); err != nil {
			return err
		}
	}
	want, err := monsWanted(ctx, env.Client, target)
	if err != nil {
		return err
	}
	return poll(ctx, env, func() (bool, string, error) {
		names, quorum, err := monQuorum(ctx, env)
		if err != nil {
			return false, "", err
		}
		message := fmt.Sprintf("waiting for %d Ceph monitors in quorum (monmap %s, quorum %s)", want, strings.Join(names, ","), strings.Join(quorum, ","))
		return len(names) >= want && len(quorum) == len(names), message, nil
	})
}

// monQuorum returns the monitors of the monmap and those in quorum.
func monQuorum(ctx context.Context, env RemoveEnv) ([]string, []string, error) {
	raw, err := cephRun(ctx, env, "quorum_status", "--format", "json")
	if err != nil {
		return nil, nil, err
	}
	var status struct {
		QuorumNames []string `json:"quorum_names"`
		MonMap      struct {
			Mons []struct {
				Name string `json:"name"`
			} `json:"mons"`
		} `json:"monmap"`
	}
	if err := json.Unmarshal(raw, &status); err != nil {
		return nil, nil, fmt.Errorf("ceph quorum_status: %w", err)
	}
	names := make([]string, 0, len(status.MonMap.Mons))
	for _, mon := range status.MonMap.Mons {
		names = append(names, mon.Name)
	}
	return names, status.QuorumNames, nil
}

// monsWanted is the monitor count of the CephCluster, or fewer when fewer
// hosts than that can take a monitor once the host is gone.
func monsWanted(ctx context.Context, c client.Client, target removalTarget) (int, error) {
	cluster := &unstructured.Unstructured{}
	cluster.SetGroupVersionKind(schema.GroupVersionKind{Group: "ceph.rook.io", Version: "v1", Kind: "CephCluster"})
	want := int64(3)
	if err := c.Get(ctx, client.ObjectKey{Namespace: storageNamespace, Name: storageNamespace}, cluster); err != nil && !apierrors.IsNotFound(err) {
		return 0, err
	} else if count, ok, _ := unstructured.NestedInt64(cluster.Object, "spec", "mon", "count"); ok && count > 0 {
		want = count
	}
	var nodes corev1.NodeList
	if err := c.List(ctx, &nodes); err != nil {
		return 0, err
	}
	hosts := int64(0)
	for _, node := range nodes.Items {
		if node.Name != target.Name && !node.Spec.Unschedulable && nodeReady(node) {
			hosts++
		}
	}
	return int(min(want, hosts)), nil
}

// stopRookOperator scales the Rook operator to 0 and waits until its pods
// are gone. An operator pod that ran on the target when it went down stays
// Terminating while its Node is NotReady: no kubelet confirms the deletion.
// It does not run, so the wait leaves it out.
func stopRookOperator(ctx context.Context, env RemoveEnv, target removalTarget) error {
	if err := scaleDeployment(ctx, env.Client, storageNamespace, rookOperatorDeployment, 0); err != nil {
		return err
	}
	return poll(ctx, env, func() (bool, string, error) {
		var pods corev1.PodList
		if err := env.Client.List(ctx, &pods, client.InNamespace(storageNamespace), client.MatchingLabels{"app": rookOperatorDeployment}); err != nil {
			return false, "", err
		}
		var node corev1.Node
		err := env.Client.Get(ctx, client.ObjectKey{Name: target.Name}, &node)
		if err != nil && !apierrors.IsNotFound(err) {
			return false, "", err
		}
		targetDown := err != nil || !nodeReady(node)
		left := slices.DeleteFunc(pods.Items, func(pod corev1.Pod) bool {
			return targetDown && pod.Spec.NodeName == target.Name && pod.DeletionTimestamp != nil
		})
		return len(left) == 0, "waiting for the Rook operator to stop", nil
	})
}

func startRookOperator(ctx context.Context, env RemoveEnv) error {
	if err := scaleDeployment(ctx, env.Client, storageNamespace, rookOperatorDeployment, 1); err != nil {
		return err
	}
	// A new operator pod runs some seconds before it has written the Ceph
	// configuration that the ceph commands read (conf_read_file fails).
	return poll(ctx, env, func() (bool, string, error) {
		if _, err := rookOperatorPod(ctx, env.Client); err != nil {
			return false, "waiting for the Rook operator to start", nil
		}
		if _, err := cephRun(ctx, env, "quorum_status", "--format", "json"); err != nil {
			return false, fmt.Sprintf("waiting for the Rook operator to start: %v", err), nil
		}
		return true, "", nil
	})
}

// forgetMon deletes what Rook keeps of a monitor: its Deployment, its
// Service and its entry in rook-ceph-mon-endpoints, which Rook and the CSI
// drivers read the monitor addresses from.
func forgetMon(ctx context.Context, c client.Client, id string) error {
	name := rookMonApp + "-" + id
	if err := client.IgnoreNotFound(c.Delete(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: storageNamespace, Name: name}})); err != nil {
		return err
	}
	if err := client.IgnoreNotFound(c.Delete(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: storageNamespace, Name: name}})); err != nil {
		return err
	}
	var endpoints corev1.ConfigMap
	if err := c.Get(ctx, client.ObjectKey{Namespace: storageNamespace, Name: rookMonEndpoints}, &endpoints); err != nil {
		return client.IgnoreNotFound(err)
	}
	patched := endpoints.DeepCopy()
	var kept []string
	address := ""
	for _, entry := range strings.Split(endpoints.Data["data"], ",") {
		if mon, addr, ok := strings.Cut(entry, "="); ok && mon == id {
			address = addr
		} else if entry != "" {
			kept = append(kept, entry)
		}
	}
	patched.Data["data"] = strings.Join(kept, ",")
	if raw := endpoints.Data["mapping"]; raw != "" {
		var mapping map[string]any
		if err := json.Unmarshal([]byte(raw), &mapping); err != nil {
			return fmt.Errorf("%s mapping: %w", rookMonEndpoints, err)
		}
		if node, ok := mapping["node"].(map[string]any); ok {
			delete(node, id)
		}
		out, _ := json.Marshal(mapping)
		patched.Data["mapping"] = string(out)
	}
	if raw := endpoints.Data["csi-cluster-config-json"]; raw != "" && address != "" {
		var clusters []map[string]any
		if err := json.Unmarshal([]byte(raw), &clusters); err != nil {
			return fmt.Errorf("%s csi-cluster-config-json: %w", rookMonEndpoints, err)
		}
		for _, cluster := range clusters {
			monitors, _ := cluster["monitors"].([]any)
			cluster["monitors"] = slices.DeleteFunc(monitors, func(m any) bool { return m == address })
		}
		out, _ := json.Marshal(clusters)
		patched.Data["csi-cluster-config-json"] = string(out)
	}
	return c.Patch(ctx, patched, client.MergeFrom(&endpoints))
}

func removeCrushHost(ctx context.Context, env RemoveEnv, target removalTarget, ceph *cephRemovalFacts) error {
	if ceph == nil {
		return nil
	}
	tree, err := readCrushTree(ctx, env)
	if err != nil {
		return err
	}
	if _, ok := tree.Hosts[target.CrushHost]; !ok {
		return nil
	}
	env.Log("removing the CRUSH host " + target.CrushHost)
	_, err = cephRun(ctx, env, "osd", "crush", "rm", target.CrushHost)
	return err
}

// waitStopped waits until the host's kubelet stops. A running kubelet would
// register the Node again, and a running etcd member would keep the
// cluster waiting for it.
//
// A host removed with --dead is down already: its Node is NotReady and the
// step passes at once. If it is Ready again, the host was not powered off
// as --confirm-powered-off said: the step fails rather than ask to stop it.
func waitStopped(ctx context.Context, env RemoveEnv, target removalTarget) error {
	return poll(ctx, env, func() (bool, string, error) {
		var node corev1.Node
		err := env.Client.Get(ctx, client.ObjectKey{Name: target.Name}, &node)
		if apierrors.IsNotFound(err) {
			return true, "", nil
		}
		if err != nil {
			return false, "", err
		}
		if env.Dead && nodeReady(node) {
			return false, "", fmt.Errorf("%s is Ready again although --dead said it is powered off. Power it off (or cut it from every network), then run the removal again", target.Name)
		}
		return !nodeReady(node), fmt.Sprintf("%s is drained. Stop it now: run `sudo k0s stop` on %s, or power it off. The removal continues when the Node is NotReady", target.Name, target.Name), nil
	})
}

func etcdMembers(ctx context.Context, env RemoveEnv) (map[string]string, error) {
	out, err := env.Local(ctx, k0s.DefaultBinary, "etcd", "member-list")
	if err != nil {
		return nil, err
	}
	var list struct {
		Members map[string]string `json:"members"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, fmt.Errorf("parse k0s etcd member-list: %w", err)
	}
	return list.Members, nil
}

func peerHost(peerURL string) (string, error) {
	parsed, err := url.Parse(peerURL)
	if err != nil {
		return "", err
	}
	host, _, err := net.SplitHostPort(parsed.Host)
	if err != nil {
		return parsed.Host, nil
	}
	return host, nil
}

func removeEtcdMember(ctx context.Context, env RemoveEnv, target removalTarget) error {
	if target.Host != nil || target.Node != nil {
		if !target.Controller {
			return nil
		}
	}
	if env.Local == nil {
		if err := leaveEtcdMember(ctx, env, target); err != nil {
			return err
		}
		return deleteEtcdObjects(ctx, env, target)
	}
	members, err := etcdMembers(ctx, env)
	if err != nil {
		return err
	}
	if peer, ok := members[target.Name]; ok {
		if len(members) < 2 {
			return fmt.Errorf("%s is the only etcd member", target.Name)
		}
		address, err := peerHost(peer)
		if err != nil {
			return err
		}
		env.Log(fmt.Sprintf("removing the etcd member %s (%s)", target.Name, address))
		if _, err := env.Local(ctx, k0s.DefaultBinary, "etcd", "leave", "--peer-address", address); err != nil {
			return err
		}
	}
	return deleteEtcdObjects(ctx, env, target)
}

// leaveEtcdMember removes the member without k0s on this machine: k0s takes
// a member out of etcd when its EtcdMember asks to leave, and reports it
// with the condition Joined=False.
func leaveEtcdMember(ctx context.Context, env RemoveEnv, target removalTarget) error {
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(etcdMemberGVK.GroupVersion().WithKind(etcdMemberGVK.Kind + "List"))
	err := env.Client.List(ctx, &list)
	if meta.IsNoMatchError(err) {
		return errors.New("the cluster has no EtcdMember kind: run bedrock node remove on a controller")
	}
	if err != nil {
		return err
	}
	var member *unstructured.Unstructured
	joined := 0
	for i := range list.Items {
		if leftEtcd(list.Items[i]) {
			continue
		}
		joined++
		if list.Items[i].GetName() == target.Name {
			member = &list.Items[i]
		}
	}
	if member == nil {
		return nil
	}
	if joined < 2 {
		return fmt.Errorf("%s is the only etcd member", target.Name)
	}
	env.Log(fmt.Sprintf("removing the etcd member %s", target.Name))
	patched := member.DeepCopy()
	if err := unstructured.SetNestedField(patched.Object, true, "spec", "leave"); err != nil {
		return err
	}
	if err := env.Client.Patch(ctx, patched, client.MergeFrom(member)); err != nil {
		return err
	}
	return poll(ctx, env, func() (bool, string, error) {
		current := member.DeepCopy()
		if err := env.Client.Get(ctx, client.ObjectKey{Name: target.Name}, current); err != nil {
			return apierrors.IsNotFound(err), "", client.IgnoreNotFound(err)
		}
		return leftEtcd(*current), fmt.Sprintf("waiting for %s to leave etcd", target.Name), nil
	})
}

func leftEtcd(member unstructured.Unstructured) bool {
	conditions, _, _ := unstructured.NestedSlice(member.Object, "status", "conditions")
	return slices.ContainsFunc(conditions, func(raw any) bool {
		condition, ok := raw.(map[string]any)
		return ok && condition["type"] == "Joined" && condition["status"] == "False"
	})
}

func deleteEtcdObjects(ctx context.Context, env RemoveEnv, target removalTarget) error {
	for _, gvk := range []schema.GroupVersionKind{etcdMemberGVK, controlNodeGVK} {
		var obj unstructured.Unstructured
		obj.SetGroupVersionKind(gvk)
		obj.SetName(target.Name)
		if err := env.Client.Delete(ctx, &obj); err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
			return fmt.Errorf("delete %s %s: %w", gvk.Kind, target.Name, err)
		}
	}
	return nil
}

type raftMember struct {
	ID      string
	Address string
}

func parseRaftServers(status []byte) []raftMember {
	var servers []raftMember
	for _, match := range raftServerLine.FindAllSubmatch(status, -1) {
		servers = append(servers, raftMember{ID: string(match[2]), Address: string(match[3])})
	}
	return servers
}

// kickRaftMember removes the host from the OVN NB and SB raft clusters. The
// operator then shrinks ovn-central to the remaining masters and waits for
// the member count, which a stale member would block.
func kickRaftMember(ctx context.Context, env RemoveEnv, target removalTarget) error {
	if !target.Master || target.Address == "" {
		return nil
	}
	var pods corev1.PodList
	if err := env.Client.List(ctx, &pods, client.InNamespace(fabricNamespace), client.MatchingLabels{"app": ovnCentralDeployment}); err != nil {
		return err
	}
	ready := slices.DeleteFunc(readyPods(pods.Items), func(pod corev1.Pod) bool { return pod.Spec.NodeName == target.Name })
	if len(ready) == 0 {
		if len(pods.Items) == 0 {
			return nil
		}
		return errors.New("no ready ovn-central pod on another master to kick the member from")
	}
	pod := ready[0].Name
	for _, db := range raftDatabases {
		out, err := env.Exec(ctx, fabricNamespace, pod, ovnCentralContainer, []string{"ovn-appctl", "-t", db.control, "cluster/status", db.database})
		if err != nil {
			return err
		}
		for _, server := range parseRaftServers(out) {
			if server.Address != target.Address {
				continue
			}
			env.Log(fmt.Sprintf("kicking %s server %s (%s) from the raft cluster", db.database, server.ID, server.Address))
			if _, err := env.Exec(ctx, fabricNamespace, pod, ovnCentralContainer, []string{"ovn-appctl", "-t", db.control, "cluster/kick", db.database, server.ID}); err != nil {
				return err
			}
		}
	}
	return nil
}

// liftFenceBlocklist removes the Ceph blocklist entries of a fenced host,
// which the fencing would lift only when the host comes back.
func liftFenceBlocklist(ctx context.Context, env RemoveEnv, target removalTarget) error {
	var host platformv1.Host
	err := env.Client.Get(ctx, client.ObjectKey{Name: target.Name}, &host)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if host.Status.Fencing == nil || len(host.Status.Fencing.Blocklist) == 0 {
		return nil
	}
	present, err := cephPresent(ctx, env.Client)
	if err != nil || !present {
		return err
	}
	env.Log("removing the Ceph blocklist entries of the fence: " + strings.Join(host.Status.Fencing.Blocklist, " "))
	return fenceCeph{client: env.Client, exec: env.Exec, target: target.Name}.unblocklist(ctx, host.Status.Fencing.Blocklist)
}

func deleteNode(ctx context.Context, env RemoveEnv, target removalTarget) error {
	node := &corev1.Node{}
	node.Name = target.Name
	return client.IgnoreNotFound(env.Client.Delete(ctx, node))
}

func deleteHostObjects(ctx context.Context, env RemoveEnv, target removalTarget) error {
	// The removal owns the host: its Node is deleted and its OSDs purged, so
	// of a maintenance only the migrations are left to undo. The removal
	// does it and drops the maintenance finalizer itself, so that the Host
	// goes also while the operator does not run.
	if err := deleteMaintenanceMigrations(ctx, env.Client, target.Name); err != nil {
		return err
	}
	var host platformv1.Host
	err := env.Client.Get(ctx, client.ObjectKey{Name: target.Name}, &host)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := ensureMaintenanceFinalizer(ctx, env.Client, &host, false); err != nil {
		return err
	}
	return client.IgnoreNotFound(env.Client.Delete(ctx, &host, client.PropagationPolicy("Background")))
}
