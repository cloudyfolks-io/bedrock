package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/version"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

var (
	// ReleaseDir holds the release directories that bedrock bundle install
	// keeps on a controller, one for each version.
	ReleaseDir = hostpaths.Rel(hostpaths.ReleaseDir)
)

const (
	coreRolloutTimeout = 5 * time.Minute
	coreCRDTimeout     = 2 * time.Minute
	coreCRDPoll        = time.Second
	coreCRDRepeat      = 10 * time.Minute
	// operatorDownAfter is longer than the operator Pod needs to start on
	// another host, and shorter than the longest pause of a crash loop.
	operatorDownAfter = 3 * time.Minute

	crdGroup          = "crds"
	coreGroup         = "bedrock"
	operatorName      = "bedrock-operator"
	operatorContainer = "operator"
	hostCRD           = "hosts.platform.cloudyfolks.io"
)

// CoreRollout moves the cluster to the release of this agent. The agent of a
// controller applies its CRDs at once, and its bedrock group once every
// controller and more than half of the hosts run it. The new operator does the
// rest.
type CoreRollout struct {
	Log     func(string)
	logged  string
	admin   client.Client
	adminAt time.Time
	// crds is the generation of the Host CRD after the last apply of the CRDs.
	crds   int64
	crdsAt time.Time
}

func (r *CoreRollout) Run(ctx context.Context, deps Deps) error {
	info, err := os.Stat(filepath.Join(deps.Root, adminKubeconfig))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, coreRolloutTimeout)
	defer cancel()
	c, err := r.client(deps, info.ModTime())
	if err != nil {
		return err
	}
	var cluster platformv1.Cluster
	if err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err != nil {
		return client.IgnoreNotFound(fmt.Errorf("read the Cluster: %w", err))
	}
	recorded := cluster.Status.Version
	if recorded == "" || recorded == deps.Version {
		r.logged, r.crds = "", 0
		return nil
	}
	for _, v := range []string{recorded, deps.Version} {
		if _, err := version.ParseSemantic(v); err != nil {
			return fmt.Errorf("cannot compare the cluster version %q with %q: %w", recorded, deps.Version, err)
		}
	}
	if !release.IsDowngrade(deps.Version, recorded) {
		return nil
	}
	dir := filepath.Join(deps.Root, ReleaseDir, deps.Version)
	spec, err := release.LoadSpec(os.DirFS(dir))
	if errors.Is(err, fs.ErrNotExist) {
		r.note(deps, "waits: this host has no release directory "+dir)
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s: %w", dir, err)
	}
	if spec.Version != deps.Version || spec.K0sVersion == "" || spec.Image == "" {
		return fmt.Errorf("%s does not describe release %s: version %q, k0s %q, image %q", dir, deps.Version, spec.Version, spec.K0sVersion, spec.Image)
	}
	// Once the Deployment names the new image the new operator owns the rest.
	// Applying again would only undo what an admin changes meanwhile.
	var operator appsv1.Deployment
	if err := c.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: operatorName}, &operator); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("read the operator Deployment: %w", err)
	}
	if operatorImage(operator) == spec.Image {
		r.note(deps, "is applied, the operator has not recorded it yet")
		return nil
	}
	var hosts platformv1.HostList
	if err := c.List(ctx, &hosts); err != nil {
		return fmt.Errorf("list the hosts: %w", err)
	}
	// Two newer releases would write their CRDs over each other in every loop.
	if newer := newerController(hosts.Items, deps.Version); newer != "" {
		r.note(deps, "waits: "+newer)
		return nil
	}
	if err := r.keepCRDs(ctx, c, deps, dir, cluster); err != nil {
		return err
	}
	maintenanceEnds := !cluster.ReleaseBeingApplied() && !operatorDown(operator, deps.Now())
	if reason := rolloutBlocker(hosts.Items, deps.Version, spec.K0sVersion, maintenanceEnds); reason != "" {
		r.note(deps, "waits: "+reason)
		return nil
	}
	return r.apply(ctx, c, deps, dir, cluster)
}

// keepCRDs applies the CRDs without waiting for the hosts: an old Host CRD
// rejects the whole status that a new agent applies, so no host could report
// the new version. An older operator that is still applying its release can
// put its CRDs back. The generation of the CRD shows that, unless it happens
// before the agent reads it, so the apply is also repeated now and then.
func (r *CoreRollout) keepCRDs(ctx context.Context, c client.Client, deps Deps, dir string, cluster platformv1.Cluster) error {
	generation, err := crdGeneration(ctx, c, hostCRD)
	if err != nil {
		return err
	}
	unchanged := r.crds != 0 && generation == r.crds
	if unchanged && deps.Now().Sub(r.crdsAt) < coreCRDRepeat {
		return nil
	}
	bundle, vars, err := keptRelease(ctx, c, dir, cluster)
	if err != nil {
		return err
	}
	if err := installCRDs(ctx, c, bundle, vars); err != nil {
		return err
	}
	if r.crds, err = crdGeneration(ctx, c, hostCRD); err != nil {
		return err
	}
	r.crdsAt = deps.Now()
	if !unchanged {
		r.Log("release " + deps.Version + " applied the CRDs over " + cluster.Status.Version)
	}
	return nil
}

func (r *CoreRollout) apply(ctx context.Context, c client.Client, deps Deps, dir string, cluster platformv1.Cluster) error {
	bundle, vars, err := keptRelease(ctx, c, dir, cluster)
	if err != nil {
		return err
	}
	r.note(deps, "applies over "+cluster.Status.Version)
	if err := installCRDs(ctx, c, bundle, vars); err != nil {
		return err
	}
	return release.ApplyGroup(ctx, c, bundle, vars, coreGroup)
}

func keptRelease(ctx context.Context, c client.Client, dir string, cluster platformv1.Cluster) (release.Bundle, map[string]string, error) {
	bundle, err := release.Load(os.DirFS(dir))
	if err != nil {
		return release.Bundle{}, nil, fmt.Errorf("%s: %w", dir, err)
	}
	vars, err := release.ClusterVars(ctx, c, cluster)
	return bundle, vars, err
}

func installCRDs(ctx context.Context, c client.Client, bundle release.Bundle, vars map[string]string) error {
	return release.InstallGroup(ctx, c, bundle, vars, release.Gates{}, coreCRDPoll, coreCRDTimeout, crdGroup, release.SkipHook, release.SkipHook)
}

func crdGeneration(ctx context.Context, c client.Client, name string) (int64, error) {
	crd := &metav1.PartialObjectMetadata{TypeMeta: metav1.TypeMeta{APIVersion: "apiextensions.k8s.io/v1", Kind: "CustomResourceDefinition"}}
	if err := c.Get(ctx, client.ObjectKey{Name: name}, crd); client.IgnoreNotFound(err) != nil {
		return 0, fmt.Errorf("read the CRD %s: %w", name, err)
	}
	return crd.Generation, nil
}

func (r *CoreRollout) client(deps Deps, modified time.Time) (client.Client, error) {
	if r.admin != nil && r.adminAt.Equal(modified) {
		return r.admin, nil
	}
	c, err := deps.AdminClient(filepath.Join(deps.Root, adminKubeconfig))
	if err != nil {
		return nil, err
	}
	r.admin, r.adminAt = c, modified
	return c, nil
}

func (r *CoreRollout) note(deps Deps, state string) {
	line := "release " + deps.Version + " " + state
	if line != r.logged {
		r.Log(line)
		r.logged = line
	}
}

func newerController(hosts []platformv1.Host, agentVersion string) string {
	for _, h := range hosts {
		if platformv1.HostHasRole(h, platformv1.RoleControlPlane) && release.IsDowngrade(h.Status.AgentVersion, agentVersion) {
			return h.Name + " runs the newer " + h.Status.AgentVersion
		}
	}
	return ""
}

// rolloutBlocker says why the hosts do not allow the components yet. An agent
// can report the new version before k0s was restarted, so both versions count.
// No host may be in maintenance, because the components roll next. That does
// not count when no maintenance can end: a failing release would then block
// the one that replaces it.
func rolloutBlocker(hosts []platformv1.Host, agentVersion, k0sVersion string, maintenanceEnds bool) string {
	var old, maintained []string
	controllers, upgraded := 0, 0
	for _, h := range hosts {
		controller := platformv1.HostHasRole(h, platformv1.RoleControlPlane)
		if controller {
			controllers++
		}
		if h.Spec.Maintenance || h.Status.Maintenance != nil {
			maintained = append(maintained, h.Name)
		}
		switch {
		case h.Status.AgentVersion == agentVersion && h.Status.K0sVersion == k0sVersion:
			upgraded++
		case controller:
			old = append(old, h.Name)
		}
	}
	count := fmt.Sprintf("%d of %d hosts upgraded", upgraded, len(hosts))
	switch {
	case controllers == 0:
		return "no host has the control-plane role"
	case len(old) > 0:
		return "controllers not upgraded: " + strings.Join(old, ", ") + "; " + count
	case 2*upgraded <= len(hosts):
		return count
	case len(maintained) > 0 && maintenanceEnds:
		return "in maintenance: " + strings.Join(maintained, ", ") + "; " + count
	}
	return ""
}

func operatorImage(deployment appsv1.Deployment) string {
	for _, container := range deployment.Spec.Template.Spec.Containers {
		if container.Name == operatorContainer {
			return container.Image
		}
	}
	return ""
}

func operatorDown(deployment appsv1.Deployment, now time.Time) bool {
	for _, condition := range deployment.Status.Conditions {
		if condition.Type == appsv1.DeploymentAvailable {
			return condition.Status != corev1.ConditionTrue && now.Sub(condition.LastTransitionTime.Time) >= operatorDownAfter
		}
	}
	return deployment.Name == ""
}
