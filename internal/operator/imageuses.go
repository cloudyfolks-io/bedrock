package operator

import (
	"cmp"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/clusters"
	"github.com/cloudyfolks-io/bedrock/internal/k0sversion"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const (
	k0sImageRepository = "quay.io/k0sproject/k0s"
	maxImageUsers      = 5
)

// The controllers of these kinds make images from a version, below these
// repositories.
var versionedRepositories = map[string][]string{
	"KubeVirt.kubevirt.io":               {"quay.io/kubevirt/"},
	"CDI.cdi.kubevirt.io":                {"quay.io/kubevirt/"},
	"AAQ.aaq.kubevirt.io":                {"quay.io/kubevirt/"},
	"Prometheus.monitoring.coreos.com":   {"quay.io/prometheus/", "quay.io/thanos/"},
	"Alertmanager.monitoring.coreos.com": {"quay.io/prometheus/"},
	"ThanosRuler.monitoring.coreos.com":  {"quay.io/thanos/"},
}

var (
	k0sVersionPattern     = regexp.MustCompile(`^(v[0-9]+\.[0-9]+\.[0-9]+)[+-](k0s\.[0-9]+)$`)
	releaseVersionPattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)
)

// imageUses collects which of the candidate images objects need. A candidate
// is a name that containerd knows an image by.
type imageUses struct {
	candidates map[string]bool
	bases      map[string]bool
	users      map[string]map[string]bool
}

func newImageUses(candidates []string) imageUses {
	uses := imageUses{candidates: map[string]bool{}, bases: map[string]bool{}, users: map[string]map[string]bool{}}
	for _, candidate := range candidates {
		uses.candidates[candidate] = true
		uses.bases[imageBase(candidate)] = true
	}
	return uses
}

// imageBase is the last path element of a reference, without tag and digest.
func imageBase(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	base, _, _ := strings.Cut(path.Base(ref), ":")
	return base
}

func splitTag(name string) (string, string) {
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") && !strings.Contains(name, "@") {
		return name[:i], name[i+1:]
	}
	return name, ""
}

// add records every candidate that a string of the object names, and the ones
// that its controller can make from a version.
func (u imageUses) add(obj unstructured.Unstructured) {
	kind := obj.GroupVersionKind().GroupKind()
	user := userName(obj)
	repositories := versionedRepositories[kind.String()]
	walkStrings(obj.Object, func(text string) {
		u.addText(user, text)
		// A string can list versions, as the Setting clusters.versions does.
		for _, token := range strings.FieldsFunc(text, isReferenceBreak) {
			if match := k0sVersionPattern.FindStringSubmatch(token); match != nil {
				u.addVersion(user, match[1]+"-"+match[2], k0sImageRepository)
			}
		}
		if releaseVersionPattern.MatchString(text) {
			for _, repository := range repositories {
				u.addVersion(user, text, repository)
			}
		}
	})
	if allowsAnyK0sVersion(obj) {
		u.addRepository(user, k0sImageRepository)
	}
	// k0smotron takes a version without the k0s suffix as its first build.
	if kind.Group == "k0smotron.io" || kind.Group == "controlplane.cluster.x-k8s.io" {
		if version, _, _ := unstructured.NestedString(obj.Object, "spec", "version"); releaseVersionPattern.MatchString(version) {
			u.addVersion(user, version+"-k0s.0", k0sImageRepository)
		}
	}
}

// userName names an object for kubectl. Several groups have a Cluster or a
// Backup, so a custom resource keeps its group.
func userName(obj unstructured.Unstructured) string {
	kind := obj.GetKind()
	if group := obj.GroupVersionKind().Group; strings.Contains(group, ".") {
		kind += "." + group
	}
	if obj.GetNamespace() == "" {
		return kind + " " + obj.GetName()
	}
	return kind + " " + obj.GetNamespace() + "/" + obj.GetName()
}

// allowsAnyK0sVersion says that a tenant cluster can ask for any k0s version.
func allowsAnyK0sVersion(obj unstructured.Unstructured) bool {
	if obj.GroupVersionKind().GroupKind() != platformv1.GroupVersion.WithKind("Setting").GroupKind() || obj.GetName() != clusters.VersionsSetting {
		return false
	}
	value, _, _ := unstructured.NestedString(obj.Object, "spec", "value")
	return strings.TrimSpace(value) == k0sversion.Any
}

func walkStrings(node any, visit func(string)) {
	switch value := node.(type) {
	case string:
		visit(value)
	case map[string]any:
		if ref := splitImage(value); ref != "" {
			visit(ref)
		}
		for _, child := range value {
			walkStrings(child, visit)
		}
	case []any:
		for _, child := range value {
			walkStrings(child, visit)
		}
	}
}

// splitImage joins an image that Helm values write as repository and tag.
func splitImage(value map[string]any) string {
	text := func(key string) string { s, _ := value[key].(string); return s }
	ref := text("repository")
	if ref == "" || text("tag") == "" && text("digest") == "" {
		return ""
	}
	if registry := text("registry"); registry != "" {
		ref = registry + "/" + ref
	}
	if tag := text("tag"); tag != "" {
		ref += ":" + tag
	}
	if digest := text("digest"); digest != "" {
		ref += "@" + digest
	}
	return ref
}

func isReferenceBreak(r rune) bool {
	return strings.ContainsRune(" \t\r\n\"'`,;=()[]{}<>|\\", r)
}

func (u imageUses) addText(user, text string) {
	for _, token := range strings.FieldsFunc(text, isReferenceBreak) {
		if _, rest, found := strings.Cut(token, "://"); found {
			token = rest
		}
		token = strings.Trim(token, ".:")
		if !u.bases[imageBase(token)] {
			continue
		}
		names, err := release.ContainerdNames(token)
		if err != nil {
			continue
		}
		for _, name := range names {
			u.mark(user, name)
		}
	}
}

func (u imageUses) addVersion(user, version, repository string) {
	for candidate := range u.candidates {
		name, tag := splitTag(candidate)
		if tag == version && (name == repository || strings.HasSuffix(repository, "/") && strings.HasPrefix(name, repository)) {
			u.mark(user, candidate)
		}
	}
}

func (u imageUses) addRepository(user, repository string) {
	for candidate := range u.candidates {
		if strings.HasPrefix(candidate, repository+":") || strings.HasPrefix(candidate, repository+"@") {
			u.mark(user, candidate)
		}
	}
}

func (u imageUses) mark(user, name string) {
	if !u.candidates[name] {
		return
	}
	if u.users[name] == nil {
		u.users[name] = map[string]bool{}
	}
	u.users[name][user] = true
}

func (u imageUses) answer() (removable []string, kept []platformv1.KeptImage) {
	for name := range u.candidates {
		users := slices.Sorted(maps.Keys(u.users[name]))
		if len(users) == 0 {
			removable = append(removable, name)
			continue
		}
		kept = append(kept, platformv1.KeptImage{Image: name, UsedBy: users[:min(len(users), maxImageUsers)]})
	}
	slices.Sort(removable)
	slices.SortFunc(kept, func(a, b platformv1.KeptImage) int { return cmp.Compare(a.Image, b.Image) })
	return removable, kept
}
