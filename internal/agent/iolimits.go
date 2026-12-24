package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/host"
)

const (
	// ioLimitInterval is how long a pod that started without an event, or a
	// limit that something else removed, stays unlimited.
	ioLimitInterval = 10 * time.Second
	// ioLimitPause keeps a burst of events of the pods to one pass.
	ioLimitPause     = time.Second
	ioSystemdTimeout = 10 * time.Second
	ioPodsShown      = 5
)

// IOLimits is what the agent keeps of the disk limits between its passes.
type IOLimits struct {
	// Write sets one line of io.max; nil is host.WriteIOMax.
	Write func(root string, pod host.PodCgroup, device string, limits host.IOMax) error

	mu      sync.Mutex
	verdict *metav1.Condition

	// The fields below belong to the one goroutine that applies.
	claims map[claimKey]claimDisk
	// attached are the disks that other pods brought to a pod. A pod keeps
	// their limits while they are mapped, also when the pod that brought one
	// is gone.
	attached map[types.UID]map[claimDisk]bool
	// accounted are the pods whose slice systemd knows to use the io controller.
	accounted map[types.UID]bool
}

type claimKey struct {
	pod   types.UID
	claim string
}

// claimDisk is what a claim of a pod is on. The type is empty when no limit of
// a volume type applies to it.
type claimDisk struct {
	volumeType  string
	pool, image string
	encrypted   bool
}

// podDisks is what the passes want of one pod.
type podDisks struct {
	limits map[string]host.IOMax
	// unknown: a claim could not be read, so no limit of the pod is removed.
	unknown bool
}

func (l *IOLimits) record(verdict metav1.Condition) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.verdict = &verdict
}

// conditions is the condition of the Host: the verdict of the last pass, or
// what the Host already says while there is none.
func (l *IOLimits) conditions(current []metav1.Condition, generation int64) []metav1.Condition {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.verdict != nil {
		verdict := *l.verdict
		verdict.ObservedGeneration = generation
		return []metav1.Condition{verdict}
	}
	for _, old := range current {
		if old.Type == platformv1.ConditionIOLimitsApplied {
			return []metav1.Condition{old}
		}
	}
	return nil
}

type ioLimitWatch struct {
	list    client.ObjectList
	options []client.ListOption
}

func ioLimitWatches(node string) []ioLimitWatch {
	return []ioLimitWatch{
		{&corev1.PodList{}, []client.ListOption{podsOfNode(node)}},
		{&storagev1.VolumeTypeList{}, nil},
	}
}

func podsOfNode(node string) client.ListOption {
	return client.MatchingFieldsSelector{Selector: fields.OneTermEqualSelector("spec.nodeName", node)}
}

// ioLimitLoop applies the limits after every change of a pod of the host or of
// a volume type, and at each interval.
func ioLimitLoop(ctx context.Context, c client.WithWatch, deps Deps, interval time.Duration) {
	events := make(chan struct{}, 1)
	var watching sync.WaitGroup
	defer watching.Wait()
	for _, watched := range ioLimitWatches(deps.Node) {
		watching.Go(func() { signalChanges(ctx, c, watched, events) })
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := ApplyIOLimits(ctx, c, deps); err != nil && ctx.Err() == nil {
			logLine(fmt.Sprintf("disk limits: %v", err))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(ioLimitPause):
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-events:
		}
	}
}

// signalChanges signals the events of a watch until the context ends. A watch
// that ends or is refused is tried again; the interval covers the gap.
func signalChanges(ctx context.Context, c client.WithWatch, watched ioLimitWatch, events chan<- struct{}) {
	for {
		if watcher, err := c.Watch(ctx, watched.list, watched.options...); err == nil {
			release := context.AfterFunc(ctx, watcher.Stop)
			for range watcher.ResultChan() {
				select {
				case events <- struct{}{}:
				default:
				}
			}
			release()
			watcher.Stop()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(ioLimitInterval):
		}
	}
}

// ApplyIOLimits gives every pod of a project on this host the limits of the
// volume types of its disks, and removes the limits that no type asks for any
// more. A pod or a disk that cannot be limited stays unlimited, and the verdict
// says so. An error means that nothing was changed.
func ApplyIOLimits(ctx context.Context, c client.Client, deps Deps) error {
	state := deps.IOLimits
	var volumeTypes storagev1.VolumeTypeList
	if err := c.List(ctx, &volumeTypes); err != nil {
		return err
	}
	limits := map[string]host.IOMax{}
	for _, volumeType := range volumeTypes.Items {
		if max := ioMaxOf(volumeType.Spec.Limits); max != (host.IOMax{}) {
			limits[volumeType.Name] = max
		}
	}
	verdict := func(status metav1.ConditionStatus, reason, message string) {
		state.record(condition(platformv1.ConditionIOLimitsApplied, status, reason, message, 0))
	}
	if !host.IOControllerAvailable(deps.Root) {
		if len(limits) == 0 {
			verdict(metav1.ConditionTrue, "Applied", "")
		} else {
			verdict(metav1.ConditionFalse, "IOControllerUnavailable", "cgroup v2 of this host has no io controller, so no disk is limited")
		}
		return nil
	}
	pods, err := tenantPods(ctx, c, deps.Node)
	if err != nil {
		return err
	}
	var failures, kataPods []string
	// A pod that starts or ends has its disks and its cgroup only in part.
	settled := func(pod corev1.Pod) bool {
		return pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp == nil
	}
	fail := func(pod corev1.Pod, format string, args ...any) {
		if settled(pod) {
			failures = append(failures, pod.Namespace+"/"+pod.Name+": "+fmt.Sprintf(format, args...))
		}
	}
	wanted := map[types.UID]*podDisks{}
	for uid := range pods {
		wanted[uid] = &podDisks{limits: map[string]host.IOMax{}}
	}
	if len(limits) > 0 {
		if err := state.wantedLimits(ctx, c, deps.Root, pods, limits, wanted, fail); err != nil {
			return err
		}
	}
	if state.accounted == nil {
		state.accounted = map[types.UID]bool{}
	}
	maps.DeleteFunc(state.accounted, func(uid types.UID, _ bool) bool { _, found := pods[uid]; return !found })
	for _, uid := range slices.Sorted(maps.Keys(pods)) {
		if err := state.applyPod(ctx, deps, uid, *wanted[uid]); err != nil {
			fail(pods[uid], "%v", err)
		}
		if kata(pods[uid]) && len(wanted[uid].limits) > 0 && settled(pods[uid]) {
			kataPods = append(kataPods, pods[uid].Namespace+"/"+pods[uid].Name)
		}
	}
	switch {
	case len(failures) > 0:
		verdict(metav1.ConditionFalse, "ApplyFailed", someOf(failures, "; "))
	case len(kataPods) > 0:
		// Lasts as long as the pod runs and nothing clears it, so it does not
		// count as a failure.
		verdict(metav1.ConditionTrue, "KataNotLimited", "Kata pods are not limited, their disk I/O is not in the cgroup of the pod: "+someOf(kataPods, ", "))
	default:
		verdict(metav1.ConditionTrue, "Applied", "")
	}
	return nil
}

func someOf(entries []string, separator string) string {
	slices.Sort(entries)
	if more := len(entries) - ioPodsShown; more > 0 {
		entries = append(entries[:ioPodsShown], fmt.Sprintf("and %d more", more))
	}
	return strings.Join(entries, separator)
}

func ioMaxOf(limits *storagev1.VolumeLimits) host.IOMax {
	var max host.IOMax
	if limits == nil {
		return max
	}
	if limits.ReadIOPS != nil {
		max.ReadIOPS = uint64(*limits.ReadIOPS)
	}
	if limits.WriteIOPS != nil {
		max.WriteIOPS = uint64(*limits.WriteIOPS)
	}
	if limits.ReadBytesPerSecond != nil {
		max.ReadBPS = uint64(limits.ReadBytesPerSecond.Value())
	}
	if limits.WriteBytesPerSecond != nil {
		max.WriteBPS = uint64(limits.WriteBytesPerSecond.Value())
	}
	return max
}

// tenantPods are the pods of this host in the namespaces of tenants that have
// not ended, and the ended ones that a pod controls: a disk that such a pod
// attached can still be in use. The pods of the platform are never limited.
func tenantPods(ctx context.Context, c client.Client, node string) (map[types.UID]corev1.Pod, error) {
	var namespaces corev1.NamespaceList
	if err := c.List(ctx, &namespaces, client.HasLabels{commonv1.LabelTenant}); err != nil {
		return nil, err
	}
	tenant := map[string]bool{}
	for _, namespace := range namespaces.Items {
		tenant[namespace.Name] = true
	}
	var list corev1.PodList
	if err := c.List(ctx, &list, podsOfNode(node)); err != nil {
		return nil, err
	}
	pods := map[types.UID]corev1.Pod{}
	for _, pod := range list.Items {
		if tenant[pod.Namespace] && (!ended(pod) || podOwner(pod) != "") {
			pods[pod.UID] = pod
		}
	}
	return pods, nil
}

func ended(pod corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
}

// wantedLimits adds to wanted the limits of every disk, per device.
func (l *IOLimits) wantedLimits(ctx context.Context, c client.Client, root string, pods map[types.UID]corev1.Pod, limits map[string]host.IOMax, wanted map[types.UID]*podDisks, fail func(corev1.Pod, string, ...any)) error {
	images, err := host.MappedRBDImages(root)
	if err != nil {
		return err
	}
	mapped := func(disk claimDisk) (string, bool) {
		index := slices.IndexFunc(images, func(i host.RBDImage) bool {
			return i.Image == disk.image && i.Pool == disk.pool && (i.Encrypted || !disk.encrypted)
		})
		if index < 0 {
			return "", false
		}
		return images[index].Device, true
	}
	if l.attached == nil {
		l.attached = map[types.UID]map[claimDisk]bool{}
	}
	claims := map[claimKey]claimDisk{}
	for uid, pod := range pods {
		// A pod that another pod controls is limited itself too: a tenant can
		// make a pod of its own with such an owner.
		var targets []types.UID
		if !ended(pod) {
			targets = []types.UID{uid}
		}
		owner := podOwner(pod)
		if owner != "" && pods[owner].Namespace == pod.Namespace {
			targets = append(targets, owner)
		} else {
			owner = ""
		}
		for _, name := range claimsOf(pod) {
			key := claimKey{uid, name}
			disk, known := l.claims[key]
			if !known {
				disk, err = readClaimDisk(ctx, c, pod.Namespace, name)
				if err != nil {
					for _, target := range targets {
						wanted[target].unknown = true
					}
					fail(pod, "claim %s: %v", name, err)
					continue
				}
			}
			claims[key] = disk
			if owner != "" && disk.image != "" {
				if l.attached[owner] == nil {
					l.attached[owner] = map[claimDisk]bool{}
				}
				l.attached[owner][disk] = true
			}
			max, limited := limits[disk.volumeType]
			if !limited {
				continue
			}
			device, found := mapped(disk)
			if !found {
				fail(pod, "the disk of claim %s is not mapped as an RBD device", name)
				continue
			}
			for _, target := range targets {
				wanted[target].limits[device] = max
			}
		}
	}
	l.claims = claims
	for owner, disks := range l.attached {
		if _, found := pods[owner]; !found {
			delete(l.attached, owner)
			continue
		}
		for disk := range disks {
			device, found := mapped(disk)
			if !found {
				delete(disks, disk)
			} else if max, limited := limits[disk.volumeType]; limited {
				wanted[owner].limits[device] = max
			}
		}
	}
	return nil
}

// podOwner is the pod that controls this one. KubeVirt attaches a disk to a
// running VM with a pod that the virt-launcher pod controls, and QEMU there
// does the I/O. A user cannot change an owner but can change labels, so no
// label counts.
func podOwner(pod corev1.Pod) types.UID {
	owner := metav1.GetControllerOf(&pod)
	if owner == nil || owner.Kind != "Pod" {
		return ""
	}
	return owner.UID
}

// claimsOf are the claims that a container of the pod uses: kubelet maps no
// other.
func claimsOf(pod corev1.Pod) []string {
	used := map[string]bool{}
	use := func(mounts []corev1.VolumeMount, devices []corev1.VolumeDevice) {
		for _, mount := range mounts {
			used[mount.Name] = true
		}
		for _, device := range devices {
			used[device.Name] = true
		}
	}
	for _, c := range slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers) {
		use(c.VolumeMounts, c.VolumeDevices)
	}
	for _, c := range pod.Spec.EphemeralContainers {
		use(c.VolumeMounts, c.VolumeDevices)
	}
	var names []string
	for _, volume := range pod.Spec.Volumes {
		switch {
		case !used[volume.Name]:
		case volume.PersistentVolumeClaim != nil:
			names = append(names, volume.PersistentVolumeClaim.ClaimName)
		case volume.Ephemeral != nil:
			names = append(names, pod.Name+"-"+volume.Name)
		}
	}
	return names
}

// readClaimDisk reads a claim and its volume. Both are fixed once the claim is
// bound, so the answer is kept for the life of the pod.
func readClaimDisk(ctx context.Context, c client.Client, namespace, name string) (claimDisk, error) {
	var claim corev1.PersistentVolumeClaim
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &claim); err != nil {
		return claimDisk{}, err
	}
	if claim.Spec.VolumeName == "" {
		return claimDisk{}, errors.New("the claim is not bound")
	}
	var volume corev1.PersistentVolume
	if err := c.Get(ctx, client.ObjectKey{Name: claim.Spec.VolumeName}, &volume); err != nil {
		return claimDisk{}, err
	}
	csi := volume.Spec.CSI
	if claim.Spec.StorageClassName == nil || csi == nil || !strings.HasSuffix(csi.Driver, ".rbd.csi.ceph.com") {
		return claimDisk{}, nil
	}
	image := csi.VolumeAttributes["imageName"]
	// A static volume, as of an adopted cluster, is named by its handle.
	if image == "" && csi.VolumeAttributes["staticVolume"] == "true" {
		image = csi.VolumeHandle
	}
	return claimDisk{
		volumeType: storagev1.TypeOfClass(*claim.Spec.StorageClassName),
		pool:       csi.VolumeAttributes["pool"],
		image:      image,
		encrypted:  csi.VolumeAttributes["encrypted"] == "true",
	}, nil
}

func kata(pod corev1.Pod) bool {
	return pod.Spec.RuntimeClassName != nil && strings.HasPrefix(*pod.Spec.RuntimeClassName, "kata")
}

// applyPod makes the io.max of the pod say what its disks want. Only this
// agent writes io.max of a pod of a project, so every other line is stale.
func (l *IOLimits) applyPod(ctx context.Context, deps Deps, uid types.UID, disks podDisks) error {
	cgroup, found := host.FindPodCgroup(deps.Root, string(uid))
	if !found {
		if len(disks.limits) == 0 {
			return nil
		}
		return errors.New("the pod has no cgroup that the agent knows, so its disks are not limited")
	}
	current, err := host.ReadIOMax(deps.Root, cgroup)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var failed []error
	if len(disks.limits) > 0 && (errors.Is(err, fs.ErrNotExist) || (cgroup.Unit != "" && !l.accounted[uid])) {
		enableCtx, cancel := context.WithTimeout(ctx, ioSystemdTimeout)
		defer cancel()
		if err := host.EnableIO(enableCtx, deps.Exec, deps.Root, cgroup); err != nil {
			failed = append(failed, err)
		} else {
			l.accounted[uid] = true
		}
		if current, err = host.ReadIOMax(deps.Root, cgroup); err != nil {
			return errors.Join(append(failed, err)...)
		}
	}
	write := l.Write
	if write == nil {
		write = host.WriteIOMax
	}
	set := func(device string, max host.IOMax) {
		if err := write(deps.Root, cgroup, device, max); err != nil {
			failed = append(failed, fmt.Errorf("io.max of device %s: %w", device, err))
		}
	}
	for _, device := range slices.Sorted(maps.Keys(disks.limits)) {
		if current[device] != disks.limits[device] {
			set(device, disks.limits[device])
		}
	}
	if !disks.unknown {
		for _, device := range slices.Sorted(maps.Keys(current)) {
			if _, keep := disks.limits[device]; !keep {
				set(device, host.IOMax{})
			}
		}
	}
	return errors.Join(failed...)
}
