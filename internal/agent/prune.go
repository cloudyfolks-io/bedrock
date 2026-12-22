package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/util/version"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/k0s"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// oldImagesMaxAge is how long an answer of the operator counts. The operator
// gives a new one every five minutes.
const oldImagesMaxAge = 15 * time.Minute

const maxImageUsers = 5

// PruneImages removes the images and tarballs of older releases that the
// operator found nothing in the cluster to need. It keeps its own and newer
// staged releases, what they also name, and what a container uses.
func PruneImages(ctx context.Context, c client.Reader, deps Deps) error {
	older, err := olderVersions(deps.Root, deps.Version)
	if err != nil || len(older) == 0 || !runsContainers(deps.Root) {
		return err
	}
	removable, err := removableImages(ctx, c, deps)
	if err != nil || len(removable) == 0 || !archiveComplete(deps.Root, deps.Version) {
		return err
	}
	tarballs, err := archivedTarballs(deps.Root)
	if err != nil {
		return err
	}
	stored, err := boundedTargets(ctx, deps)
	if err != nil {
		return err
	}
	used, err := usedDigests(ctx, deps, stored)
	if err != nil {
		return err
	}
	plan, err := planPrune(deps.Root, older, tarballs, stored, used, removable)
	if err != nil {
		return err
	}
	// Each agent lists all Hosts here, so only with something to remove.
	if len(plan.images) > 0 || len(plan.tarballs) > 0 {
		if ready, err := hostsRunRelease(ctx, c, deps.Version); err != nil || !ready {
			return err
		}
	}
	// The images go first: a cut-off run still has the tarballs that name them.
	for _, name := range plan.images {
		if err := removeImage(ctx, deps, name); err != nil {
			return err
		}
	}
	if len(plan.images) > 0 {
		logLine(fmt.Sprintf("removed %d images of older releases", len(plan.images)))
	}
	for _, tarball := range plan.tarballs {
		if err := removeIfPresent(tarball.Path); err != nil {
			return err
		}
	}
	return removeEmptyArchives(deps.Root, older)
}

// removableImages is empty unless the cluster runs the release of this agent
// and the operator of that release answered a short while ago.
func removableImages(ctx context.Context, c client.Reader, deps Deps) (map[string]bool, error) {
	var cluster platformv1.Cluster
	err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster)
	// A new agent runs before the operator that grants the read.
	if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) || meta.IsNoMatchError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	answer := cluster.Status.OldImages
	if !release.Settled(cluster, deps.Version) || answer == nil || answer.Release != deps.Version || deps.Now().Sub(answer.CheckedAt.Time).Abs() > oldImagesMaxAge {
		return nil, nil
	}
	removable := map[string]bool{}
	for _, name := range answer.Removable {
		removable[name] = true
	}
	return removable, nil
}

// hostsRunRelease says that every host runs the release own and none is in
// maintenance. The answer of the operator can be minutes old, a host can have
// changed since.
func hostsRunRelease(ctx context.Context, c client.Reader, own string) (bool, error) {
	var hosts platformv1.HostList
	if err := c.List(ctx, &hosts); err != nil {
		return false, err
	}
	return !slices.ContainsFunc(hosts.Items, func(host platformv1.Host) bool {
		return host.Spec.Maintenance || host.Status.Maintenance != nil || host.Status.AgentVersion != own
	}), nil
}

func olderVersions(root, own string) ([]string, error) {
	if _, err := version.ParseSemantic(own); err != nil {
		return nil, nil
	}
	entries, err := os.ReadDir(filepath.Join(root, archiveDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var older []string
	for _, entry := range entries {
		if release.IsDowngrade(own, entry.Name()) {
			older = append(older, entry.Name())
		}
	}
	return older, err
}

// olderImagesStatus keeps the last report when the images cannot be read.
func olderImagesStatus(ctx context.Context, deps Deps, previous platformv1.HostStatus) ([]string, []platformv1.KeptImage) {
	images, err := olderImages(ctx, deps)
	if err != nil {
		logLine(fmt.Sprintf("images of older releases: %v", err))
		return previous.OlderImages, previous.OlderImagesInUse
	}
	inUse, err := imagesInUse(ctx, deps, images)
	if err != nil {
		logLine(fmt.Sprintf("images of older releases in use: %v", err))
		return images, previous.OlderImagesInUse
	}
	return images, inUse
}

// imagesInUse says which containers of this host use one of the images. Their
// tarballs stay, whatever the operator answers.
func imagesInUse(ctx context.Context, deps Deps, images []string) ([]platformv1.KeptImage, error) {
	if len(images) == 0 {
		return nil, nil
	}
	stored, err := boundedTargets(ctx, deps)
	if err != nil {
		return nil, err
	}
	used, err := usedDigests(ctx, deps, stored)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	var out []platformv1.KeptImage
	for _, image := range images {
		users := map[string]bool{}
		for _, id := range used[stored[image]] {
			// Each name is a call, and hundreds of pods can use one image.
			if len(users) == maxImageUsers {
				break
			}
			if names[id] == "" {
				names[id] = containerUser(ctx, deps, id)
			}
			users[names[id]] = true
		}
		if len(users) == 0 {
			continue
		}
		out = append(out, platformv1.KeptImage{Image: image, UsedBy: slices.Sorted(maps.Keys(users))})
	}
	return out, nil
}

// containerUser names the pod of a container, or else the container itself.
func containerUser(ctx context.Context, deps Deps, id string) string {
	callCtx, cancel := context.WithTimeout(ctx, ctrCallTimeout)
	defer cancel()
	out, err := deps.Exec.Run(callCtx, k0s.DefaultBinary, "ctr", "--namespace", "k8s.io", "containers", "info", id)
	var info struct{ Labels map[string]string }
	if err != nil || json.Unmarshal([]byte(out), &info) != nil || info.Labels["io.kubernetes.pod.name"] == "" {
		return "container " + id
	}
	return "Pod " + info.Labels["io.kubernetes.pod.namespace"] + "/" + info.Labels["io.kubernetes.pod.name"]
}

// olderImages are the names that only older releases in the archive give an
// image, with the repository@digest that containerd also knows it by. The
// operator says which of them the cluster needs.
func olderImages(ctx context.Context, deps Deps) ([]string, error) {
	older, err := olderVersions(deps.Root, deps.Version)
	if err != nil || len(older) == 0 || !runsContainers(deps.Root) {
		return nil, err
	}
	tarballs, err := archivedTarballs(deps.Root)
	if err != nil {
		return nil, err
	}
	stored, err := boundedTargets(ctx, deps)
	if err != nil {
		return nil, err
	}
	kept := keptNames(older, tarballs)
	found := map[string]bool{}
	for _, tarball := range tarballs {
		if !slices.Contains(older, tarball.Version) {
			continue
		}
		for _, name := range tarball.Names {
			if !kept[name] {
				found[name] = true
			}
			if alias := digestName(name, stored); alias != "" && !kept[alias] {
				found[alias] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(found)), nil
}

// keptNames are the names that the own and newer releases give their images.
func keptNames(older []string, tarballs []archivedTarball) map[string]bool {
	kept := map[string]bool{}
	for _, tarball := range tarballs {
		if slices.Contains(older, tarball.Version) {
			continue
		}
		for _, name := range tarball.Names {
			kept[name] = true
		}
	}
	return kept
}

func repositoryName(name string) string {
	repository, _, _ := strings.Cut(name, "@")
	if tag := strings.LastIndex(repository, ":"); tag > strings.LastIndex(repository, "/") {
		return repository[:tag]
	}
	return repository
}

// digestName is the repository@digest name of a stored image, or "".
func digestName(name string, stored map[string]string) string {
	alias := repositoryName(name) + "@" + stored[name]
	if _, found := stored[alias]; !found {
		return ""
	}
	return alias
}

// archiveComplete is false while the images of this release are not all
// here: nothing then says which images it names.
func archiveComplete(root, own string) bool {
	dir := archiveVersionDir(root, own)
	spec, err := readBundleSpec(filepath.Join(dir, release.BundleFileName))
	if err != nil {
		return false
	}
	files := []string{airgapFile}
	for _, image := range spec.Images {
		files = append(files, image.File)
	}
	return !slices.ContainsFunc(files, func(file string) bool {
		_, err := os.Stat(filepath.Join(dir, file))
		return err != nil
	})
}

func boundedTargets(ctx context.Context, deps Deps) (map[string]string, error) {
	callCtx, cancel := context.WithTimeout(ctx, ctrCallTimeout)
	defer cancel()
	return containerdTargets(callCtx, deps.Exec, k0s.DefaultBinary)
}

// usedDigests returns the containers of this host by image digest. A
// container names its image by any of its references, so names do not tell.
func usedDigests(ctx context.Context, deps Deps, stored map[string]string) (map[string][]string, error) {
	callCtx, cancel := context.WithTimeout(ctx, ctrCallTimeout)
	defer cancel()
	out, err := deps.Exec.Run(callCtx, k0s.DefaultBinary, "ctr", "--namespace", "k8s.io", "containers", "ls")
	if err != nil {
		return nil, err
	}
	used := map[string][]string{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] == "CONTAINER" || fields[1] == "-" {
			continue
		}
		digest, found := stored[fields[1]]
		if !found {
			_, digest, found = strings.Cut(fields[1], "@")
		}
		if !found {
			return nil, fmt.Errorf("cannot tell which image the container %s uses, no image is removed", fields[0])
		}
		used[digest] = append(used[digest], fields[0])
	}
	return used, nil
}

type prunePlan struct {
	images   []string
	tarballs []archivedTarball
}

// planPrune removes a tarball only as a whole: else the sync would import its
// removed images again.
func planPrune(root string, older []string, tarballs []archivedTarball, stored map[string]string, used map[string][]string, removable map[string]bool) (prunePlan, error) {
	for _, tarball := range tarballs {
		if len(tarball.Names) == 0 && !slices.Contains(older, tarball.Version) {
			return prunePlan{}, fmt.Errorf("%s names no image, no image is removed", tarball.Path)
		}
	}
	protected := keptNames(older, tarballs)
	// A newer release that lists a file it does not have keeps the old copy.
	wanted := map[string]bool{}
	for keptVersion, files := range releaseLists(root) {
		for _, file := range files {
			if _, err := os.Stat(filepath.Join(archiveVersionDir(root, keptVersion), file)); err != nil && !slices.Contains(older, keptVersion) {
				wanted[file] = true
			}
		}
	}
	needed := func(name string) bool {
		if protected[name] {
			return false
		}
		alias := digestName(name, stored)
		return len(used[stored[name]]) > 0 || !removable[name] || alias != "" && !protected[alias] && !removable[alias]
	}
	var plan prunePlan
	var held []archivedTarball
	for _, tarball := range tarballs {
		if !slices.Contains(older, tarball.Version) {
			continue
		}
		if len(tarball.Names) == 0 || wanted[tarball.File] || slices.ContainsFunc(tarball.Names, needed) {
			held = append(held, tarball)
			continue
		}
		plan.tarballs = append(plan.tarballs, tarball)
	}
	for _, tarball := range held {
		for _, name := range tarball.Names {
			protected[name] = true
		}
	}
	remove := map[string]bool{}
	for _, tarball := range plan.tarballs {
		for _, name := range tarball.Names {
			if _, present := stored[name]; present && !protected[name] {
				remove[name] = true
			}
		}
	}
	// Aliases go first: a later run finds them only through the names.
	plan.images = slices.Concat(aliases(stored, remove, protected, used), slices.Sorted(maps.Keys(remove)))
	return plan, nil
}

// aliases returns the references that the CRI plugin adds to an image, the
// image ID and repository@digest. Left alone, they keep a removed image
// stored and pinned. A protected name is never one of them: a release can
// name an image by repository@digest alone.
func aliases(stored map[string]string, remove, protected map[string]bool, used map[string][]string) []string {
	derived := map[string]bool{}
	for name := range remove {
		derived[repositoryName(name)+"@"+stored[name]] = true
	}
	isAlias := func(name string) bool {
		return !protected[name] && (strings.HasPrefix(name, "sha256:") || derived[name])
	}
	gone := map[string]bool{}
	for name := range remove {
		gone[stored[name]] = len(used[stored[name]]) == 0
	}
	for name, digest := range stored {
		if !remove[name] && !isAlias(name) {
			gone[digest] = false
		}
	}
	var out []string
	for name, digest := range stored {
		if gone[digest] && isAlias(name) && !remove[name] {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

func removeImage(ctx context.Context, deps Deps, name string) error {
	callCtx, cancel := context.WithTimeout(ctx, ctrCallTimeout)
	defer cancel()
	_, err := deps.Exec.Run(callCtx, k0s.DefaultBinary, "ctr", "--namespace", "k8s.io", "images", "rm", name)
	return err
}

func removeEmptyArchives(root string, older []string) error {
	for _, name := range older {
		dir := archiveVersionDir(root, name)
		left, err := filepath.Glob(filepath.Join(dir, "*.tar"))
		if err != nil {
			return err
		}
		if len(left) > 0 {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		if err := os.Remove(filepath.Dir(dir)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			logLine(fmt.Sprintf("image archive %s: %v", name, err))
		}
	}
	return nil
}
