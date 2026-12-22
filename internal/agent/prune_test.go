package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	sigyaml "sigs.k8s.io/yaml"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// ctrExec is the image store and the containers of a host.
type ctrExec struct {
	images     map[string]string
	containers map[string]string
	pods       map[string]string
	removed    []string
	failRm     string
	infos      int
}

func (e *ctrExec) Run(_ context.Context, _ string, args ...string) (string, error) {
	switch command := strings.Join(args[3:], " "); {
	case command == "images ls":
		out := "REF TYPE DIGEST SIZE PLATFORMS LABELS\n"
		for name, digest := range e.images {
			out += name + " application/vnd.oci.image.index.v1+json " + digest + " 1.0 MiB linux/amd64 io.cri-containerd.pinned=pinned\n"
		}
		return out, nil
	case command == "containers ls":
		out := "CONTAINER IMAGE RUNTIME\n"
		for id, image := range e.containers {
			out += id + " " + image + " io.containerd.runc.v2\n"
		}
		return out, nil
	case strings.HasPrefix(command, "containers info "):
		e.infos++
		id := strings.TrimPrefix(command, "containers info ")
		namespace, pod, _ := strings.Cut(e.pods[id], "/")
		return `{"ID":"` + id + `","Labels":{"io.kubernetes.pod.namespace":"` + namespace + `","io.kubernetes.pod.name":"` + pod + `"}}`, nil
	case strings.HasPrefix(command, "images rm "):
		name := strings.TrimPrefix(command, "images rm ")
		if name == e.failRm {
			return "", errors.New("ctr failed")
		}
		delete(e.images, name)
		e.removed = append(e.removed, name)
		return name, nil
	}
	return "", errors.New("unexpected " + strings.Join(args, " "))
}

func (e *ctrExec) names() []string {
	var names []string
	for name := range e.images {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// archiveRelease puts a release with one tarball for each image, and the
// airgap tarball naming them too, into the archive.
func archiveRelease(t *testing.T, root, version string, refs ...string) {
	t.Helper()
	spec := release.BundleSpec{Version: version}
	for _, ref := range refs {
		file := release.ImageFileName(ref)
		spec.Images = append(spec.Images, release.BundleImage{Ref: ref, File: file})
		writeFixtureFile(t, archiveFile(root, version, file), "tar of "+ref)
	}
	raw, err := sigyaml.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, archiveFile(root, version, release.BundleFileName), string(raw))
	writeFixtureFile(t, archiveFile(root, version, airgapFile), string(k0sAirgapIndex(t)))
}

const (
	oldImageRef    = "quay.io/a/b:1"
	sharedImageRef = "quay.io/a/c:1"
	newImageRef    = "quay.io/a/b:2"
	stagedImageRef = "quay.io/a/b:3"
	olderImageRef  = "quay.io/a/b:0"
)

func pruneFixture(t *testing.T) (Deps, *ctrExec) {
	t.Helper()
	root := t.TempDir()
	archiveRelease(t, root, "v0.1.0", oldImageRef, sharedImageRef)
	archiveRelease(t, root, "v0.2.0", newImageRef, sharedImageRef)
	writeFixtureFile(t, filepath.Join(root, containerdSocket), "")
	exec := &ctrExec{
		images:     map[string]string{oldImageRef: "sha256:old", sharedImageRef: "sha256:shared", newImageRef: "sha256:new", "sha256:oldid": "sha256:old", "quay.io/a/b@sha256:old": "sha256:old", "sha256:sharedid": "sha256:shared"},
		containers: map[string]string{},
	}
	for _, names := range namesByFile(archiveVersionDir(root, "v0.2.0")) {
		for _, name := range names {
			if exec.images[name] == "" {
				exec.images[name] = "sha256:" + name
			}
		}
	}
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	return Deps{Root: root, Version: "v0.2.0", Exec: exec, Now: func() time.Time { return now }}, exec
}

// answered is a cluster that records the release, with the answer of the
// operator that lets every image the host reports go.
func answered(t *testing.T, deps Deps, recorded string, change ...func(*platformv1.Cluster, *platformv1.Host)) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := bedrockapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	images, err := olderImages(context.Background(), deps)
	if err != nil {
		t.Fatal(err)
	}
	cluster := &platformv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName},
		Status: platformv1.ClusterStatus{Version: recorded, OldImages: &platformv1.OldImagesStatus{
			Release: deps.Version, CheckedAt: metav1.NewTime(deps.Now()), Removable: images,
		}},
	}
	host := &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "node-b"}, Status: platformv1.HostStatus{AgentVersion: deps.Version}}
	for _, apply := range change {
		apply(cluster, host)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, host).Build()
}

func pruneNow(t *testing.T, deps Deps) {
	t.Helper()
	if err := PruneImages(context.Background(), answered(t, deps, deps.Version), deps); err != nil {
		t.Fatal(err)
	}
}

func versionsIn(root string) []string {
	entries, _ := os.ReadDir(filepath.Join(root, archiveDir))
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestPruneImagesRemovesOnlyWhatTheOldReleaseAloneNames(t *testing.T) {
	deps, exec := pruneFixture(t)
	pruneNow(t, deps)
	want := []string{newImageRef, sharedImageRef, "sha256:sharedid"}
	for _, name := range want {
		if exec.images[name] == "" {
			t.Errorf("%s removed: %v", name, exec.removed)
		}
	}
	for _, name := range []string{oldImageRef, "sha256:oldid", "quay.io/a/b@sha256:old"} {
		if exec.images[name] != "" {
			t.Errorf("%s left, removed %v", name, exec.removed)
		}
	}
	if got := versionsIn(deps.Root); !slices.Equal(got, []string{"v0.2.0"}) {
		t.Fatalf("archives %v", got)
	}
	removed := len(exec.removed)
	pruneNow(t, deps)
	if len(exec.removed) != removed {
		t.Fatalf("second run removed %v", exec.removed[removed:])
	}
}

func TestPruneImagesKeepsNewerStagedReleases(t *testing.T) {
	deps, exec := pruneFixture(t)
	archiveRelease(t, deps.Root, "v0.3.0", stagedImageRef, oldImageRef)
	exec.images[stagedImageRef] = "sha256:staged"
	pruneNow(t, deps)
	if exec.images[stagedImageRef] == "" || exec.images[oldImageRef] == "" {
		t.Fatalf("removed %v", exec.removed)
	}
	if got := versionsIn(deps.Root); !slices.Equal(got, []string{"v0.2.0", "v0.3.0"}) {
		t.Fatalf("archives %v", got)
	}
}

func TestPruneImagesKeepsAReleaseNameThatLooksLikeAnAlias(t *testing.T) {
	deps, exec := pruneFixture(t)
	const digest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	pinned := "quay.io/a/b@" + digest
	archiveRelease(t, deps.Root, "v0.2.0", newImageRef, sharedImageRef, pinned)
	exec.images[oldImageRef], exec.images["sha256:oldid"], exec.images[pinned] = digest, digest, digest
	delete(exec.images, "quay.io/a/b@sha256:old")
	pruneNow(t, deps)
	if exec.images[pinned] == "" || exec.images["sha256:oldid"] == "" || exec.images[oldImageRef] != "" {
		t.Fatalf("images %v, removed %v", exec.names(), exec.removed)
	}
}

func TestPruneImagesKeepsWhatAContainerUses(t *testing.T) {
	for _, ref := range []string{oldImageRef, "sha256:oldid", "quay.io/a/b@sha256:old"} {
		deps, exec := pruneFixture(t)
		exec.containers["running"] = ref
		pruneNow(t, deps)
		if exec.images[oldImageRef] == "" || exec.images["sha256:oldid"] == "" {
			t.Fatalf("container on %s: removed %v", ref, exec.removed)
		}
		if _, err := os.Stat(archiveFile(deps.Root, "v0.1.0", release.ImageFileName(oldImageRef))); err != nil {
			t.Fatalf("container on %s: tarball gone: %v", ref, err)
		}
		delete(exec.containers, "running")
		pruneNow(t, deps)
		if exec.images[oldImageRef] != "" || len(versionsIn(deps.Root)) != 1 {
			t.Fatalf("after the container went: %v %v", exec.names(), versionsIn(deps.Root))
		}
	}
}

func TestPruneImagesWaits(t *testing.T) {
	type change = func(*platformv1.Cluster, *platformv1.Host)
	with := func(apply change) func(*testing.T, *Deps) client.Client {
		return func(t *testing.T, d *Deps) client.Client { return answered(t, *d, d.Version, apply) }
	}
	cases := map[string]func(*testing.T, *Deps) client.Client{
		"the cluster runs the old release": func(t *testing.T, d *Deps) client.Client { return answered(t, *d, "v0.1.0") },
		"the cluster runs a newer release": func(t *testing.T, d *Deps) client.Client { return answered(t, *d, "v0.3.0") },
		"the release is being applied": with(func(c *platformv1.Cluster, _ *platformv1.Host) {
			c.Status.Conditions = []metav1.Condition{{Type: commonv1.ConditionProgressing, Status: metav1.ConditionTrue, Reason: platformv1.ReasonApplyingRelease}}
		}),
		"the operator gave no answer": with(func(c *platformv1.Cluster, _ *platformv1.Host) { c.Status.OldImages = nil }),
		"the answer is of another release": with(func(c *platformv1.Cluster, _ *platformv1.Host) {
			c.Status.OldImages.Release = "v0.1.0"
		}),
		"the answer is old": with(func(c *platformv1.Cluster, _ *platformv1.Host) {
			c.Status.OldImages.CheckedAt = metav1.NewTime(c.Status.OldImages.CheckedAt.Add(-time.Hour))
		}),
		"a host runs the old release": with(func(_ *platformv1.Cluster, h *platformv1.Host) { h.Status.AgentVersion = "v0.1.0" }),
		"a host asks for maintenance": with(func(_ *platformv1.Cluster, h *platformv1.Host) { h.Spec.Maintenance = true }),
		"a host leaves maintenance": with(func(_ *platformv1.Cluster, h *platformv1.Host) {
			h.Status.Maintenance = &platformv1.HostMaintenanceStatus{Phase: platformv1.MaintenancePhaseLeaving}
		}),
		"the own release is not complete": func(t *testing.T, d *Deps) client.Client {
			c := answered(t, *d, d.Version)
			os.Remove(archiveFile(d.Root, "v0.2.0", release.ImageFileName(newImageRef)))
			return c
		},
		"containerd does not run": func(t *testing.T, d *Deps) client.Client {
			c := answered(t, *d, d.Version)
			os.Remove(filepath.Join(d.Root, containerdSocket))
			return c
		},
		"a development build": func(t *testing.T, d *Deps) client.Client {
			d.Version = "dev"
			return answered(t, *d, "dev")
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			deps, exec := pruneFixture(t)
			c := setup(t, &deps)
			if err := PruneImages(context.Background(), c, deps); err != nil {
				t.Fatal(err)
			}
			if len(exec.removed) != 0 || len(versionsIn(deps.Root)) != 2 {
				t.Fatalf("removed %v, archives %v", exec.removed, versionsIn(deps.Root))
			}
		})
	}
}

// What the operator does not name as removable stays: an image that an object
// needs, and one that it has not looked at yet.
func TestPruneImagesKeepsWhatTheOperatorDoesNotLetGo(t *testing.T) {
	for _, needed := range []string{oldImageRef, "quay.io/a/b@sha256:old"} {
		deps, exec := pruneFixture(t)
		c := answered(t, deps, deps.Version, func(c *platformv1.Cluster, _ *platformv1.Host) {
			c.Status.OldImages.Removable = slices.DeleteFunc(c.Status.OldImages.Removable, func(name string) bool { return name == needed })
		})
		if err := PruneImages(context.Background(), c, deps); err != nil {
			t.Fatal(err)
		}
		if exec.images[oldImageRef] == "" || len(versionsIn(deps.Root)) != 2 {
			t.Fatalf("%s: removed %v, archives %v", needed, exec.removed, versionsIn(deps.Root))
		}
	}
}

func TestOlderImagesAreTheNamesOfOlderReleasesAlone(t *testing.T) {
	deps, _ := pruneFixture(t)
	archiveRelease(t, deps.Root, "v0.0.9", olderImageRef, newImageRef)
	archiveRelease(t, deps.Root, "v0.3.0", stagedImageRef)
	got, err := olderImages(context.Background(), deps)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{olderImageRef, oldImageRef, "quay.io/a/b@sha256:old"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestPruneImagesRemovesNothingWhenItCannotTell(t *testing.T) {
	deps, exec := pruneFixture(t)
	exec.containers["unknown"] = "quay.io/a/gone:1"
	if err := PruneImages(context.Background(), answered(t, deps, deps.Version), deps); err == nil || len(exec.removed) != 0 {
		t.Fatalf("err %v removed %v", err, exec.removed)
	}
	deps, exec = pruneFixture(t)
	c := answered(t, deps, deps.Version)
	writeFixtureFile(t, archiveFile(deps.Root, "v0.2.0", airgapFile), "no names")
	if err := PruneImages(context.Background(), c, deps); err == nil || len(exec.removed) != 0 {
		t.Fatalf("err %v removed %v", err, exec.removed)
	}
}

func TestPruneImagesKeepsTheLastCopyThatANewerReleaseLists(t *testing.T) {
	deps, _ := pruneFixture(t)
	archiveRelease(t, deps.Root, "v0.3.0", stagedImageRef, oldImageRef)
	os.Remove(archiveFile(deps.Root, "v0.3.0", release.ImageFileName(oldImageRef)))
	pruneNow(t, deps)
	if _, err := os.Stat(archiveFile(deps.Root, "v0.1.0", release.ImageFileName(oldImageRef))); err != nil {
		t.Fatalf("the only copy is gone: %v", err)
	}
}

func TestPruneImagesRepeatsAfterACutOff(t *testing.T) {
	for _, fails := range []string{"sha256:oldid", oldImageRef} {
		deps, exec := pruneFixture(t)
		exec.failRm = fails
		if err := PruneImages(context.Background(), answered(t, deps, deps.Version), deps); err == nil {
			t.Fatal("no error")
		}
		if len(versionsIn(deps.Root)) != 2 {
			t.Fatal("the tarballs must stay until the images are gone")
		}
		exec.failRm = ""
		pruneNow(t, deps)
		if exec.images["sha256:oldid"] != "" || exec.images[oldImageRef] != "" || len(versionsIn(deps.Root)) != 1 {
			t.Fatalf("cut at %s: images %v archives %v", fails, exec.names(), versionsIn(deps.Root))
		}
	}
}

type countingLists struct {
	client.Reader
	lists int
}

func (c *countingLists) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	c.lists++
	return c.Reader.List(ctx, list, opts...)
}

func TestPruneImagesListsHostsOnlyWithSomethingToRemove(t *testing.T) {
	deps, exec := pruneFixture(t)
	exec.containers["running"] = oldImageRef
	pruneNow(t, deps)
	c := &countingLists{Reader: answered(t, deps, deps.Version)}
	if err := PruneImages(context.Background(), c, deps); err != nil {
		t.Fatal(err)
	}
	if c.lists != 0 || len(versionsIn(deps.Root)) != 2 {
		t.Fatalf("%d lists, archives %v", c.lists, versionsIn(deps.Root))
	}
}

func TestOlderImagesStatusNamesThePodThatUsesAnImage(t *testing.T) {
	deps, exec := pruneFixture(t)
	exec.containers["one"], exec.containers["two"], exec.containers["bare"] = oldImageRef, "sha256:oldid", "quay.io/a/b@sha256:old"
	exec.containers["current"] = newImageRef
	exec.pods = map[string]string{"one": "vms/launcher", "two": "vms/launcher"}
	images, inUse := olderImagesStatus(context.Background(), deps, platformv1.HostStatus{})
	users := []string{"Pod vms/launcher", "container bare"}
	want := []platformv1.KeptImage{{Image: oldImageRef, UsedBy: users}, {Image: "quay.io/a/b@sha256:old", UsedBy: users}}
	if len(images) != 2 || !reflect.DeepEqual(inUse, want) {
		t.Fatalf("images %v, in use %+v", images, inUse)
	}
}

// Every tick asks this, and one image can have hundreds of containers.
func TestOlderImagesStatusAsksForAFewContainersOfAnImage(t *testing.T) {
	deps, exec := pruneFixture(t)
	exec.pods = map[string]string{}
	for i := range 200 {
		id := fmt.Sprintf("c%03d", i)
		exec.containers[id], exec.pods[id] = oldImageRef, "vms/launcher-"+id
	}
	_, inUse := olderImagesStatus(context.Background(), deps, platformv1.HostStatus{})
	if len(inUse) != 2 || len(inUse[0].UsedBy) != maxImageUsers || exec.infos != maxImageUsers {
		t.Fatalf("%d calls, in use %+v", exec.infos, inUse)
	}
}

// The sandboxes of running pods keep the pause image of the old k0s.
func TestPruneImagesKeepsTheOldAirgapWhileASandboxUsesIt(t *testing.T) {
	deps, exec := pruneFixture(t)
	const pause = "quay.io/k0sproject/pause:old"
	writeFixtureFile(t, archiveFile(deps.Root, "v0.1.0", airgapFile), string(tarWith(t, "manifest.json", `[{"RepoTags":["`+pause+`","quay.io/k0sproject/kube-proxy:old"]}]`)))
	exec.images[pause], exec.images["quay.io/k0sproject/kube-proxy:old"] = "sha256:pause", "sha256:proxy"
	exec.containers["sandbox"] = pause
	pruneNow(t, deps)
	if exec.images[pause] == "" || exec.images["quay.io/k0sproject/kube-proxy:old"] == "" || exec.images[oldImageRef] != "" {
		t.Fatalf("images %v", exec.names())
	}
	if _, err := os.Stat(archiveFile(deps.Root, "v0.1.0", airgapFile)); err != nil {
		t.Fatalf("airgap tarball gone: %v", err)
	}
}
