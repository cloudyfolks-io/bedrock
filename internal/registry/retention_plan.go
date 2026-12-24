package registry

import (
	"cmp"
	"maps"
	"path"
	"regexp"
	"slices"
	"time"

	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory"
)

// A manifest that was pushed less than this ago can be on its way to a tag or
// into an index.
const retentionGrace = 24 * time.Hour

// A tag of this form belongs to the manifest of the digest: a signature, an
// attestation or the list of its referrers.
var attachedTag = regexp.MustCompile(`^(sha256|sha512)-([a-f0-9]{64,128})(\..*)?$`)

// removal is what the rules remove of one repository, in the order in which
// it is removed.
type removal struct{ tags, manifests []string }

// planRetention says what the rules remove. It removes nothing while neither
// keepLastN nor retainDays is set, and nothing that it is not sure about.
func planRetention(rule registryv1.RegistryRetention, held inventory.Contents, now time.Time) (removal, error) {
	var plan removal
	pattern := cmp.Or(rule.TagPattern, "*")
	if _, err := path.Match(pattern, ""); err != nil {
		return removal{}, err
	}
	if rule.KeepLastN == nil && rule.RetainDays == nil {
		return plan, nil
	}
	var matched []string
	for _, tag := range slices.Sorted(maps.Keys(held.Tags)) {
		ok, err := path.Match(pattern, tag)
		if err != nil {
			return removal{}, err
		}
		if ok && !attachedTag.MatchString(tag) {
			matched = append(matched, tag)
		}
	}
	slices.SortStableFunc(matched, func(a, b string) int { return held.Tags[b].Written.Compare(held.Tags[a].Written) })
	for index, tag := range matched {
		written := held.Tags[tag].Written
		// Of tags that are as old as the last one that is kept, none is the
		// newer one.
		if rule.KeepLastN != nil && (index < int(*rule.KeepLastN) || written.Equal(held.Tags[matched[*rule.KeepLastN-1]].Written)) {
			continue
		}
		if rule.RetainDays != nil && now.Sub(written) < time.Duration(*rule.RetainDays)*24*time.Hour {
			continue
		}
		plan.tags = append(plan.tags, tag)
	}
	slices.Sort(plan.tags)
	if !rule.RetainUntagged {
		plan.manifests = unneeded(held, plan.tags, now)
	}
	return plan, nil
}

// unneeded are the manifests that no tag names once removed is gone, and that
// nothing else needs. An index comes before its images, and a manifest before
// what refers to it.
func unneeded(held inventory.Contents, removed []string, now time.Time) []string {
	kept := map[string]bool{}
	for tag, link := range held.Tags {
		if slices.Contains(removed, tag) {
			continue
		}
		kept[link.Digest] = true
		if match := attachedTag.FindStringSubmatch(tag); match != nil {
			kept[match[1]+":"+match[2]] = true
		}
	}
	parents := map[string][]string{}
	for digest, manifest := range held.Manifests {
		// What it names is not known, so anything may be needed.
		if manifest.Unread {
			return nil
		}
		for _, child := range manifest.Children {
			parents[child] = append(parents[child], digest)
		}
	}
	gone := map[string]bool{}
	var plan []string
	for found := true; found; {
		found = false
		for _, digest := range slices.Sorted(maps.Keys(held.Manifests)) {
			manifest := held.Manifests[digest]
			_, subjectThere := held.Manifests[manifest.Subject]
			switch {
			case gone[digest], kept[digest], now.Sub(manifest.Written) < retentionGrace:
			case subjectThere && !gone[manifest.Subject]:
			case slices.ContainsFunc(parents[digest], func(parent string) bool { return !gone[parent] }):
			default:
				gone[digest], found = true, true
				plan = append(plan, digest)
			}
		}
	}
	return plan
}

// names says what a cleanup removed or would remove of a repository.
func (r removal) names(repository string) []string {
	var names []string
	for _, tag := range r.tags {
		names = append(names, repository+":"+tag)
	}
	for _, digest := range r.manifests {
		names = append(names, repository+"@"+digest)
	}
	return names
}
