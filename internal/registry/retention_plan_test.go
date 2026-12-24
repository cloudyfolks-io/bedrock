package registry

import (
	"slices"
	"strings"
	"testing"
	"time"

	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory"
)

var planned = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

func daysOld(days int) time.Time { return planned.Add(-time.Duration(days) * 24 * time.Hour) }

func digestOf(letter string) string { return "sha256:" + strings.Repeat(letter, 64) }

func number(n int32) *int32 { return &n }

// tagged is a repository whose tags name manifests of their own, pushed that
// many days ago.
func tagged(ages map[string]int) inventory.Contents {
	held := inventory.Contents{Tags: map[string]inventory.TagLink{}, Manifests: map[string]inventory.Manifest{}}
	for tag, age := range ages {
		digest := "sha256:" + tag
		held.Tags[tag] = inventory.TagLink{Digest: digest, Written: daysOld(age)}
		held.Manifests[digest] = inventory.Manifest{Written: daysOld(age)}
	}
	return held
}

func expectPlan(t *testing.T, rule registryv1.RegistryRetention, held inventory.Contents, tags, manifests []string, inUse ...string) {
	t.Helper()
	used := map[string]bool{}
	for _, digest := range inUse {
		used[digest] = true
	}
	plan, err := planRetention(rule, held, used, planned)
	if err != nil {
		t.Fatal(err)
	}
	gotTags, gotManifests := plan.split()
	slices.Sort(gotTags)
	if !slices.Equal(gotTags, tags) || !slices.Equal(gotManifests, manifests) {
		t.Fatalf("plan removes tags %v and manifests %v, want %v and %v", gotTags, gotManifests, tags, manifests)
	}
}

func TestRetentionKeepsATagThatAnyRuleKeeps(t *testing.T) {
	held := tagged(map[string]int{"a": 1, "b": 10, "c": 20, "d": 40, "dev-e": 50})
	keep := registryv1.RegistryRetention{RetainUntagged: true}
	// Without a rule about tags nothing goes.
	expectPlan(t, keep, held, nil, nil)
	expectPlan(t, registryv1.RegistryRetention{}, held, nil, nil)
	newest := keep
	newest.KeepLastN = number(2)
	expectPlan(t, newest, held, []string{"c", "d", "dev-e"}, nil)
	young := keep
	young.RetainDays = number(30)
	expectPlan(t, young, held, []string{"d", "dev-e"}, nil)
	both := keep
	both.KeepLastN, both.RetainDays = number(4), number(5)
	expectPlan(t, both, held, []string{"dev-e"}, nil)
	pattern := keep
	pattern.KeepLastN, pattern.TagPattern = number(1), "dev-*"
	expectPlan(t, pattern, held, nil, nil)
	pattern.TagPattern = "?"
	expectPlan(t, pattern, held, []string{"b", "c", "d"}, nil)
	pattern.TagPattern = "["
	if _, err := planRetention(pattern, held, nil, planned); err == nil {
		t.Fatal("a bad pattern planned something")
	}
}

func TestRetentionKeepsBothTagsOfTheSameAgeAtTheBoundary(t *testing.T) {
	held := tagged(map[string]int{"a": 1, "b": 10, "c": 10, "d": 40})
	expectPlan(t, registryv1.RegistryRetention{KeepLastN: number(2), RetainUntagged: true}, held, []string{"d"}, nil)
}

func TestRetentionKeepsAManifestThatAnotherTagNames(t *testing.T) {
	held := tagged(map[string]int{"new": 2, "old": 10})
	held.Tags["also"] = inventory.TagLink{Digest: "sha256:old", Written: daysOld(1)}
	rule := registryv1.RegistryRetention{KeepLastN: number(2)}
	expectPlan(t, rule, held, []string{"old"}, nil)
}

func TestRetentionRemovesOnlyUntaggedManifestsThatNothingNeeds(t *testing.T) {
	var (
		child, orphanChild, keptIndex, goneIndex = digestOf("1"), digestOf("2"), digestOf("3"), digestOf("4")
		signed, referrer, deadReferrer, young    = digestOf("5"), digestOf("6"), digestOf("7"), digestOf("8")
		signature, lone, subjectOfYoung          = digestOf("9"), digestOf("a"), digestOf("b")
	)
	old := inventory.Manifest{Written: daysOld(5)}
	held := inventory.Contents{
		Tags: map[string]inventory.TagLink{
			"multi": {Digest: keptIndex, Written: daysOld(5)},
			"sha256-" + strings.TrimPrefix(signed, "sha256:") + ".sig": {Digest: signature, Written: daysOld(5)},
		},
		Manifests: map[string]inventory.Manifest{
			child: old, orphanChild: old, signed: old, signature: old, lone: old,
			keptIndex:    {Written: daysOld(5), Children: []string{child}},
			goneIndex:    {Written: daysOld(5), Children: []string{orphanChild}},
			referrer:     {Written: daysOld(5), Subject: keptIndex},
			deadReferrer: {Written: daysOld(5), Subject: digestOf("f")},
			young:        {Written: planned.Add(-23 * time.Hour), Children: []string{subjectOfYoung}},
			// The young index keeps its child.
			subjectOfYoung: old,
		},
	}
	// A signature does not keep what it signs: it goes with it.
	rule := registryv1.RegistryRetention{KeepLastN: number(1)}
	signatureTag := "sha256-" + strings.TrimPrefix(signed, "sha256:") + ".sig"
	expectPlan(t, rule, held, []string{signatureTag}, []string{goneIndex, signed, signature, deadReferrer, lone, orphanChild})
	rule.RetainUntagged = true
	expectPlan(t, rule, held, nil, nil)
}

func TestRetentionRemovesAReferrerAfterItsSubject(t *testing.T) {
	subject, referrer, again := digestOf("e"), digestOf("1"), digestOf("2")
	held := inventory.Contents{Manifests: map[string]inventory.Manifest{
		subject:  {Written: daysOld(5)},
		referrer: {Written: daysOld(5), Subject: subject},
		again:    {Written: daysOld(5), Subject: referrer},
	}}
	expectPlan(t, registryv1.RegistryRetention{RetainDays: number(1)}, held, nil, []string{subject, referrer, again})
}

func TestRetentionRemovesNoManifestOfARepositoryWithOneThatItCannotRead(t *testing.T) {
	held := tagged(map[string]int{"a": 1, "b": 10})
	held.Manifests[digestOf("1")] = inventory.Manifest{Written: daysOld(5)}
	held.Manifests[digestOf("2")] = inventory.Manifest{Written: daysOld(5), Unread: true}
	expectPlan(t, registryv1.RegistryRetention{KeepLastN: number(1)}, held, []string{"b"}, nil)
}

func attachedTo(digest, suffix string) string {
	return "sha256-" + strings.TrimPrefix(digest, "sha256:") + suffix
}

func TestRetentionRemovesAttachedTagsWithTheirSubject(t *testing.T) {
	var (
		subject, signature, ofSignature = digestOf("1"), digestOf("2"), digestOf("3")
		list, listed                    = digestOf("4"), digestOf("5")
	)
	old := inventory.Manifest{Written: daysOld(5)}
	link := func(digest string) inventory.TagLink { return inventory.TagLink{Digest: digest, Written: daysOld(5)} }
	held := func() inventory.Contents {
		return inventory.Contents{
			Tags: map[string]inventory.TagLink{
				attachedTo(subject, ".sig"):    link(signature),
				attachedTo(signature, ".sbom"): link(ofSignature),
				attachedTo(subject, ""):        link(list),
			},
			Manifests: map[string]inventory.Manifest{
				subject: old, signature: old, ofSignature: old,
				list:   {Written: daysOld(5), Children: []string{listed}},
				listed: {Written: daysOld(5), Subject: subject},
			},
		}
	}
	rule := registryv1.RegistryRetention{RetainDays: number(1)}
	tags := []string{attachedTo(subject, ""), attachedTo(subject, ".sig"), attachedTo(signature, ".sbom")}
	slices.Sort(tags)
	expectPlan(t, rule, held(), tags, []string{subject, signature, ofSignature, list, listed})

	untagged := rule
	untagged.RetainUntagged = true
	expectPlan(t, untagged, held(), nil, nil)

	// Every other reason of the subject keeps what is attached to it.
	tagged := held()
	tagged.Tags["v1"] = inventory.TagLink{Digest: subject, Written: daysOld(0)}
	expectPlan(t, rule, tagged, nil, nil)
	expectPlan(t, rule, held(), nil, nil, subject)

	// A signature of a moment ago is a reason to keep the image for now.
	fresh := held()
	fresh.Manifests[signature] = inventory.Manifest{Written: planned.Add(-time.Hour)}
	expectPlan(t, rule, fresh, nil, nil)

	// A signature that has a tag of its own stays without the one of the image.
	own := held()
	own.Tags["keep"] = inventory.TagLink{Digest: signature, Written: daysOld(0)}
	expectPlan(t, rule, own, []string{attachedTo(subject, ""), attachedTo(subject, ".sig")}, []string{subject, list, listed})
}

// cosign can keep signatures in another repository than their images, so what
// is signed is not there.
func TestRetentionKeepsAnAttachedTagWhoseSubjectIsElsewhere(t *testing.T) {
	signature := digestOf("2")
	held := inventory.Contents{
		Tags:      map[string]inventory.TagLink{attachedTo(digestOf("1"), ".sig"): {Digest: signature, Written: daysOld(5)}},
		Manifests: map[string]inventory.Manifest{signature: {Written: daysOld(5)}},
	}
	expectPlan(t, registryv1.RegistryRetention{RetainDays: number(1)}, held, nil, nil)
}

// A tag of the digest of its own manifest keeps nothing.
func TestRetentionRemovesAManifestThatOnlyItsOwnDigestTagNames(t *testing.T) {
	own := digestOf("1")
	held := inventory.Contents{
		Tags:      map[string]inventory.TagLink{attachedTo(own, ""): {Digest: own, Written: daysOld(5)}},
		Manifests: map[string]inventory.Manifest{own: {Written: daysOld(5)}},
	}
	expectPlan(t, registryv1.RegistryRetention{RetainDays: number(1)}, held, []string{attachedTo(own, "")}, []string{own})
}

func TestRetentionKeepsWhatAWorkloadNames(t *testing.T) {
	used, child, index, lone := digestOf("1"), digestOf("2"), digestOf("3"), digestOf("4")
	old := inventory.Manifest{Written: daysOld(5)}
	held := inventory.Contents{Manifests: map[string]inventory.Manifest{
		used: old, child: old, lone: old, index: {Written: daysOld(5), Children: []string{child}},
	}}
	rule := registryv1.RegistryRetention{RetainDays: number(1)}
	expectPlan(t, rule, held, nil, []string{lone}, used, index)
}
