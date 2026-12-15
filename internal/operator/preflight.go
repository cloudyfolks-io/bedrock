package operator

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/roles"
)

const (
	allowShutdownAnnotation = "bedrock.cloudyfolks.io/allow-shutdown"
	certificateMargin       = 7 * 24 * time.Hour
	kubeletReservePercent   = 15
)

var (
	vmiGVK = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachineInstance"}
	vmGVK  = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachine"}
)

type preflightInput struct {
	Cluster   v1alpha1.Cluster
	Running   string
	To        string
	Target    *v1alpha1.Release
	Hosts     []v1alpha1.Host
	Nodes     []corev1.Node
	Ceph      cephReport
	CephError string
	VMIs      []unstructured.Unstructured
	VMs       []unstructured.Unstructured
	Now       time.Time

	// KuredLocks are the Nodes for which kured holds its reboot lock.
	KuredLocks  []string
	CephxCipher string
}

func preflight(ctx context.Context, env upgradeEnv, cluster v1alpha1.Cluster) (phaseResult, error) {
	in, err := gatherPreflight(ctx, env, cluster)
	if err != nil {
		return phaseResult{}, err
	}
	if problem := preflightProblem(in); problem != "" {
		return phaseResult{Blocked: problem}, nil
	}
	if err := addons.CheckRetiredProducts(ctx, env.reader(), in.Running, in.Target.Spec); err != nil {
		return phaseResult{Blocked: err.Error()}, nil
	}
	return phaseResult{Done: true}, nil
}

func recheckRetiredProducts(ctx context.Context, env upgradeEnv, cluster v1alpha1.Cluster) error {
	if cluster.Status.Upgrade == nil || env.Bundle.Spec.Version != cluster.Status.Upgrade.To {
		return nil
	}
	return addons.CheckRetiredProducts(ctx, env.reader(), cluster.Status.Upgrade.From, env.Bundle.Spec)
}

func gatherPreflight(ctx context.Context, env upgradeEnv, cluster v1alpha1.Cluster) (preflightInput, error) {
	to := cluster.Status.Upgrade.To
	target, err := optionalRelease(ctx, env.reader(), to)
	if err != nil {
		return preflightInput{}, err
	}
	var hosts v1alpha1.HostList
	if err := env.Client.List(ctx, &hosts); err != nil {
		return preflightInput{}, err
	}
	var nodes corev1.NodeList
	if err := env.Client.List(ctx, &nodes); err != nil {
		return preflightInput{}, err
	}
	vmis, err := listKind(ctx, env.Client, vmiGVK)
	if err != nil {
		return preflightInput{}, err
	}
	vms, err := listKind(ctx, env.Client, vmGVK)
	if err != nil {
		return preflightInput{}, err
	}
	values, err := settingValues(ctx, env.Client)
	if err != nil {
		return preflightInput{}, err
	}
	locks, err := kuredLocks(ctx, env.reader())
	if err != nil {
		return preflightInput{}, err
	}
	ceph, cephErr := readCeph(ctx, env.Client, env.Exec)
	return preflightInput{
		Cluster:   cluster,
		Running:   cluster.Status.Version,
		To:        to,
		Target:    target,
		Hosts:     hosts.Items,
		Nodes:     nodes.Items,
		Ceph:      ceph,
		CephError: errorText(cephErr),
		VMIs:      vmis,
		VMs:       vms,
		Now:       time.Now(),

		KuredLocks:  locks,
		CephxCipher: values[cephxCipherKey],
	}, nil
}

// optionalRelease reads the Release name. Preflight and the switch read
// the Release of the target with the API reader: bedrock upgrade creates
// it just before it sets spec.desiredVersion, and the cache can miss it.
func optionalRelease(ctx context.Context, c client.Reader, name string) (*v1alpha1.Release, error) {
	var found v1alpha1.Release
	err := c.Get(ctx, client.ObjectKey{Name: name}, &found)
	if errors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &found, nil
}

func listKind(ctx context.Context, c client.Client, gvk schema.GroupVersionKind) ([]unstructured.Unstructured, error) {
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	err := c.List(ctx, &list)
	if meta.IsNoMatchError(err) {
		return nil, nil
	}
	return list.Items, err
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func preflightProblem(in preflightInput) string {
	checks := []func(preflightInput) []string{adoptionProblems, releaseProblems, depotProblems, nodeProblems, spareProblems, cordonProblems, kuredProblems, hostProblems, etcdProblems, cephProblems, cephxProblems, vmProblems}
	var problems []string
	for _, check := range checks {
		problems = append(problems, check(in)...)
	}
	return strings.Join(problems, "; ")
}

func adoptionProblems(in preflightInput) []string {
	if in.Cluster.Spec.Storage.Adopt == nil {
		return nil
	}
	phase := adoptPhase(in.Cluster)
	if phase == v1alpha1.ReasonAdopted {
		return nil
	}
	return []string{fmt.Sprintf("storage adoption in progress (%s)", cmp.Or(phase, "NotStarted"))}
}

func etcdProblems(in preflightInput) []string {
	if problem := etcdProblem(in.Hosts); problem != "" {
		return []string{problem}
	}
	return nil
}

func releaseProblems(in preflightInput) []string {
	if release.IsDowngrade(in.Running, in.To) {
		return []string{fmt.Sprintf("release: %s is older than the running %s: a downgrade is not supported", in.To, in.Running)}
	}
	if in.Target == nil {
		return []string{fmt.Sprintf("release: Release/%s does not exist", in.To)}
	}
	var problems []string
	if ready := meta.FindStatusCondition(in.Target.Status.Conditions, v1alpha1.ConditionReady); ready != nil && ready.Status == metav1.ConditionFalse {
		problems = append(problems, fmt.Sprintf("release: Release/%s is not ready: %s", in.To, ready.Message))
	}
	if !v1alpha1.ReleaseAllowsUpgrade(*in.Target, in.Running) {
		problems = append(problems, fmt.Sprintf("release: %s does not list %s in upgradeFrom", in.To, in.Running))
	}
	return problems
}

func depotProblems(in preflightInput) []string {
	var problems []string
	for _, arch := range nodeArchitectures(in.Nodes) {
		if _, ok := depotBundle(in.Hosts, in.To, arch); !ok {
			problems = append(problems, fmt.Sprintf("depot: no host serves %s for %s", in.To, arch))
		}
	}
	return problems
}

func nodeArchitectures(nodes []corev1.Node) []string {
	var arches []string
	for _, node := range nodes {
		if arch := node.Status.NodeInfo.Architecture; !slices.Contains(arches, arch) {
			arches = append(arches, arch)
		}
	}
	slices.Sort(arches)
	return arches
}

func depotBundle(hosts []v1alpha1.Host, version, arch string) (v1alpha1.DepotBundle, bool) {
	var largest v1alpha1.DepotBundle
	found := false
	for _, host := range hosts {
		if host.Status.Depot == nil {
			continue
		}
		for _, bundle := range host.Status.Depot.Bundles {
			if bundle.Version == version && bundle.Arch == arch && (!found || bundle.Bytes > largest.Bytes) {
				largest, found = bundle, true
			}
		}
	}
	return largest, found
}

func largestBundleBytes(hosts []v1alpha1.Host, version string) int64 {
	var largest int64
	for _, host := range hosts {
		if host.Status.Depot == nil {
			continue
		}
		for _, bundle := range host.Status.Depot.Bundles {
			if bundle.Version == version {
				largest = max(largest, bundle.Bytes)
			}
		}
	}
	return largest
}

func findNode(nodes []corev1.Node, name string) (corev1.Node, bool) {
	for _, node := range nodes {
		if node.Name == name {
			return node, true
		}
	}
	return corev1.Node{}, false
}

func nodeReady(node corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

func nodeProblems(in preflightInput) []string {
	var problems []string
	for _, node := range in.Nodes {
		if !nodeReady(node) {
			problems = append(problems, fmt.Sprintf("nodes: %s is not Ready", node.Name))
		}
	}
	for _, host := range in.Hosts {
		if node, ok := findNode(in.Nodes, host.Name); ok && host.Status.Hostname != node.Name {
			problems = append(problems, fmt.Sprintf("nodes: host %s reports hostname %q, its Node is %s", host.Name, host.Status.Hostname, node.Name))
		}
	}
	return problems
}

func spareProblems(in preflightInput) []string {
	blocked := slices.DeleteFunc(slices.Clone(in.Nodes), schedulable)
	count := len(in.Nodes) - len(blocked)
	if len(in.Nodes) < 2 || count >= 2 {
		return nil
	}
	var actions []string
	for _, node := range blocked {
		actions = append(actions, blockedNodeActions(node)...)
	}
	return []string{fmt.Sprintf("nodes: a drain needs 2 schedulable Nodes, found %d of %d: %s, or join another Node with the workload role", count, len(in.Nodes), strings.Join(actions, ", "))}
}

func blockedNodeActions(node corev1.Node) []string {
	cordoned := node.Spec.Unschedulable
	needsWorkloadRole := false
	var otherTaints []string
	for _, taint := range node.Spec.Taints {
		if !blocksScheduling(taint) {
			continue
		}
		switch taint.Key {
		case corev1.TaintNodeUnschedulable:
			cordoned = true
		case roles.NoWorkloadTaint:
			needsWorkloadRole = true
		default:
			otherTaints = append(otherTaints, taint.ToString())
		}
	}
	var actions []string
	if cordoned {
		actions = append(actions, node.Name+": uncordon it")
	}
	if needsWorkloadRole {
		actions = append(actions, node.Name+": give its Host the workload role")
	}
	for _, taint := range otherTaints {
		actions = append(actions, node.Name+": remove the taint "+taint)
	}
	return actions
}

// cordonProblems refuses an upgrade while a Node is cordoned. Someone
// cordoned it for a reason (kured, an admin, a removal), and the upgrade
// would uncordon it after its drain. A Node of a Host in maintenance is
// named once, by hostProblems.
func cordonProblems(in preflightInput) []string {
	var problems []string
	for _, node := range in.Nodes {
		if !nodeCordoned(node) || slices.ContainsFunc(in.Hosts, func(host v1alpha1.Host) bool { return host.Name == node.Name && inMaintenance(host) }) {
			continue
		}
		problems = append(problems, fmt.Sprintf("nodes: %s is cordoned; finish the work that cordoned it and uncordon it (kubectl uncordon %s), because the upgrade uncordons every Node it drains", node.Name, node.Name))
	}
	return problems
}

func nodeCordoned(node corev1.Node) bool {
	return node.Spec.Unschedulable || slices.ContainsFunc(node.Spec.Taints, func(taint corev1.Taint) bool {
		return taint.Key == corev1.TaintNodeUnschedulable && blocksScheduling(taint)
	})
}

// kuredProblems refuses an upgrade while kured holds its reboot lock: kured
// then drains and reboots a host while the upgrade drains another one.
func kuredProblems(in preflightInput) []string {
	var problems []string
	for _, node := range in.KuredLocks {
		problems = append(problems, fmt.Sprintf("kured: kured holds its reboot lock for %s (annotation %s on the DaemonSet %s/%s); wait until kured has rebooted the host and released the lock", node, KuredNodeLockAnnotation, kuredNamespace, kuredDaemonSet))
	}
	return problems
}

func inMaintenance(host v1alpha1.Host) bool {
	return host.Spec.Maintenance || host.Status.Maintenance != nil
}

func hostProblems(in preflightInput) []string {
	var problems []string
	for _, host := range in.Hosts {
		if inMaintenance(host) {
			problems = append(problems, fmt.Sprintf("hosts: %s is in maintenance; end the maintenance first (spec.maintenance: false)", host.Name))
		}
		problems = append(problems, hostCheckProblems(in, host)...)
	}
	return problems
}

func hostCheckProblems(in preflightInput, host v1alpha1.Host) []string {
	checks := host.Status.Checks
	if checks == nil {
		return []string{fmt.Sprintf("hosts: %s reports no checks", host.Name)}
	}
	var problems []string
	switch {
	case checks.CertificatesNotAfter == nil:
		problems = append(problems, fmt.Sprintf("certificates: %s reports no expiry", host.Name))
	case !checks.CertificatesNotAfter.After(in.Now.Add(certificateMargin)):
		problems = append(problems, fmt.Sprintf("certificates: %s expires %s, less than 7 days away", host.Name, checks.CertificatesNotAfter.UTC().Format(time.RFC3339)))
	}
	if !checks.TimeSynced {
		problems = append(problems, fmt.Sprintf("time: %s clock is not synchronized", host.Name))
	}
	if need := diskNeed(in, host); checks.VarLibFreeBytes < need {
		problems = append(problems, fmt.Sprintf("disk: %s has %s free in /var/lib, needs %s", host.Name, gibibytes(checks.VarLibFreeBytes), gibibytes(need)))
	}
	return problems
}

func diskNeed(in preflightInput, host v1alpha1.Host) int64 {
	return 2*hostBundleBytes(in, host) + kubeletReserve(in, host)
}

func kubeletReserve(in preflightInput, host v1alpha1.Host) int64 {
	if _, ok := findNode(in.Nodes, host.Name); !ok {
		return 0
	}
	return host.Status.Checks.VarLibSizeBytes * kubeletReservePercent / 100
}

func hostBundleBytes(in preflightInput, host v1alpha1.Host) int64 {
	node, ok := findNode(in.Nodes, host.Name)
	if !ok {
		return largestBundleBytes(in.Hosts, in.To)
	}
	bundle, _ := depotBundle(in.Hosts, in.To, node.Status.NodeInfo.Architecture)
	return bundle.Bytes
}

func gibibytes(bytes int64) string {
	return fmt.Sprintf("%.1f GiB", float64(bytes)/float64(int64(1)<<30))
}

func cephProblems(in preflightInput) []string {
	if in.CephError != "" {
		return []string{"ceph: " + in.CephError}
	}
	if problem := cephHealthProblem(in.Ceph); problem != "" {
		return []string{problem}
	}
	return nil
}

func cephxProblems(in preflightInput) []string {
	return cephxKernelProblems(in.CephxCipher, in.Hosts)
}

func vmProblems(in preflightInput) []string {
	var problems []string
	for _, instance := range in.VMIs {
		migratable, reason := liveMigratable(instance)
		if migratable || allowsShutdown(in.VMs, instance.GetNamespace(), instance.GetName()) {
			continue
		}
		problems = append(problems, fmt.Sprintf("vms: %s/%s cannot live-migrate (%s) and lacks %s=true", instance.GetNamespace(), instance.GetName(), reason, allowShutdownAnnotation))
	}
	return problems
}

func liveMigratable(instance unstructured.Unstructured) (bool, string) {
	conditions, _, _ := unstructured.NestedSlice(instance.Object, "status", "conditions")
	for _, item := range conditions {
		condition, _ := item.(map[string]any)
		if condition["type"] == "LiveMigratable" {
			reason, _ := condition["reason"].(string)
			return condition["status"] == "True", reason
		}
	}
	return false, "no LiveMigratable condition"
}

func allowsShutdown(vms []unstructured.Unstructured, namespace, name string) bool {
	for _, vm := range vms {
		if vm.GetNamespace() == namespace && vm.GetName() == name {
			return vm.GetAnnotations()[allowShutdownAnnotation] == "true"
		}
	}
	return false
}
