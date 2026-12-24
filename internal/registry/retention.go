package registry

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory"
	"github.com/cloudyfolks-io/bedrock/internal/registry/token"
)

// Retention removes images of a project for good. It plans from what the
// bucket holds, shows the plan in the status before a scheduled cleanup, and
// removes through the gate, like every write, while the gate holds manifest pushes.

const (
	ConditionRetentionReady = "RetentionReady"
	// AnnotationRetention on a Registry starts a cleanup, once for each value.
	AnnotationRetention = "bedrock.cloudyfolks.io/run-retention"

	reasonNoRule     = "NoRule"
	reasonBadPattern = "InvalidTagPattern"
	reasonSuspended  = "ProjectSuspended"
	reasonPushRuns   = "PushRunning"
	reasonRunning    = "Running"

	gateAddress = "http://registry-gate." + Namespace + ".svc:8080"
	// The subject of the tokens that the operator signs for itself.
	retentionSubject = "bedrock-retention"

	// A cleanup holds one of the few workers, so a long one goes on later.
	retentionPass = 2 * time.Minute
	// Pushes wait while retention holds them, so it lets them in between.
	retentionHold  = 30 * time.Second
	retentionBatch = 50
	listedRemovals = 50
)

// The token goes to the gate and nowhere else: through no proxy, and after no
// redirect.
var gateClient = &http.Client{
	Transport:     &http.Transport{},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

var (
	errPushRuns   = errors.New("a manifest is pushed now")
	errCollecting = errors.New("the garbage collection runs")
	errChanged    = errors.New("the Registry or its project changed")
)

func interval(schedule string) time.Duration {
	switch schedule {
	case "off":
		return 0
	case "hourly":
		return time.Hour
	}
	return 24 * time.Hour
}

func timeAfter(now time.Time, interval time.Duration) *metav1.Time {
	if interval == 0 {
		return nil
	}
	return &metav1.Time{Time: now.Add(interval)}
}

func rulesOf(rule *registryv1.RegistryRetention) string {
	raw, _ := json.Marshal(rule)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// retained is the tree of the Registry and the bucket that holds it.
type retained struct {
	registry *registryv1.Registry
	bucket   inventory.Bucket
	tree     string
}

// retain runs the retention rules of the Registry when their time has come and
// writes into status what the next cleanup would remove and what the last one
// did. The condition is nil without rules. The duration says when to look
// again, zero means no earlier than usual.
func (r *RegistryReconciler) retain(ctx context.Context, registry *registryv1.Registry, status *registryv1.RegistryStatus) (*metav1.Condition, time.Duration) {
	rule := registry.Spec.Retention
	if rule == nil {
		status.NextRetention = nil
		return nil, 0
	}
	now := r.now().UTC().Truncate(time.Second)
	annotation := registry.Annotations[AnnotationRetention]
	next := status.NextRetention.DeepCopy()
	if next == nil {
		// A request that is older than the rules does not start them.
		next = &registryv1.RegistryRetentionPlan{Request: annotation}
	}
	// New rules wait for their first time, so their plan can be read before.
	if rules := rulesOf(rule); next.Rules != rules {
		next.Rules, next.Time = rules, timeAfter(now, interval(rule.Schedule))
		forgetPreview(next)
	}
	status.NextRetention = next
	condition := func(ok bool, reason, message string) *metav1.Condition {
		c := &metav1.Condition{Type: ConditionRetentionReady, Status: metav1.ConditionFalse, Reason: reason, Message: message, ObservedGeneration: registry.Generation}
		if ok {
			c.Status = metav1.ConditionTrue
		}
		return c
	}
	failed := func(err error) (*metav1.Condition, time.Duration) {
		logf.FromContext(ctx).Error(err, "apply the retention rules")
		return condition(false, reasonFailed, "the cleanup cannot run now and is tried again: "+err.Error()), retryRequeue
	}
	if rule.KeepLastN == nil && rule.RetainDays == nil {
		next.Time, next.Request = nil, annotation
		return condition(false, reasonNoRule, "nothing is removed while neither keepLastN nor retainDays is set"), 0
	}
	if _, err := path.Match(rule.TagPattern, ""); err != nil {
		next.Time, next.Request = nil, annotation
		return condition(false, reasonBadPattern, "nothing is removed: tagPattern is no valid pattern"), 0
	}
	var namespace corev1.Namespace
	if err := r.Client.Get(ctx, client.ObjectKey{Name: registry.Namespace}, &namespace); err != nil {
		return failed(err)
	}
	if commonv1.Suspended(&namespace) {
		// A resumed project has a whole interval before anything goes.
		next.Time, next.Request = timeAfter(now, interval(rule.Schedule)), annotation
		forgetPreview(next)
		return condition(false, reasonSuspended, "nothing is removed while the project is suspended"), 0
	}
	if !namespace.DeletionTimestamp.IsZero() {
		return nil, 0
	}
	owned := registry.DeepCopy()
	owned.Status.Path = status.Path
	tree, ok := treeOf(owned)
	if !ok {
		return nil, 0
	}
	bucket, found, err := r.store(ctx)
	if err != nil {
		return failed(err)
	}
	if !found {
		return failed(errors.New("the object store identity is not ready"))
	}
	held := retained{registry: owned, bucket: bucket, tree: tree}
	shown := next.Previewed
	if err := r.preview(ctx, held, next, now); err != nil {
		return failed(err)
	}
	asked := annotation != "" && annotation != next.Request
	due := next.Time != nil && !now.Before(next.Time.Time)
	// The time passed while no preview could be written.
	if due && !shown {
		next.Time, due = timeAfter(now, interval(rule.Schedule)), false
	}
	if asked || due {
		run := status.LastRetention.DeepCopy()
		if run == nil || !run.Incomplete {
			run = &registryv1.RegistryRetentionRun{}
		}
		err := r.cleanUp(ctx, held, run)
		if run.RemovedTags+run.RemovedManifests > 0 {
			run.Time, run.Incomplete = metav1.Time{Time: now}, err != nil
			status.LastRetention = run
		}
		if err != nil {
			switch {
			case errors.Is(err, errPushRuns):
				return condition(false, reasonPushRuns, "the cleanup waits for a push to end"), retryRequeue
			case errors.Is(err, errCollecting):
				return condition(false, reasonCollecting, "the cleanup waits until the garbage collection has ended"), pendingRequeue
			case errors.Is(err, errChanged):
				return condition(false, reasonRunning, "the cleanup starts over: the Registry changed"), pendingRequeue
			case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
				return condition(false, reasonRunning, "the cleanup goes on"), pendingRequeue
			}
			return failed(err)
		}
		next.Time, next.Request = timeAfter(now, interval(rule.Schedule)), annotation
		forgetPreview(next)
		if err := r.preview(ctx, held, next, now); err != nil {
			return failed(err)
		}
	}
	if next.Time == nil {
		return condition(true, reasonReady, "a cleanup runs on request"), 0
	}
	return condition(true, reasonReady, "the next cleanup runs at "+next.Time.UTC().Format(time.RFC3339)), max(next.Time.Sub(now), time.Second)
}

func forgetPreview(next *registryv1.RegistryRetentionPlan) {
	next.Previewed, next.Tags, next.Manifests, next.Remove = false, 0, 0, nil
}

// preview writes into next what the rules would remove now.
func (r *RegistryReconciler) preview(ctx context.Context, held retained, next *registryv1.RegistryRetentionPlan, now time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(r.ScanTimeout, scanDeadline))
	defer cancel()
	repositories, err := r.scanner.Contents(ctx, held.bucket, held.tree, "")
	if err != nil {
		return err
	}
	used, err := r.usedFor(ctx, held.registry)
	if err != nil {
		return err
	}
	var tags, manifests int64
	var listed []string
	for _, name := range slices.Sorted(maps.Keys(repositories)) {
		plan, err := planRetention(*held.registry.Spec.Retention, repositories[name], used, now)
		if err != nil {
			return err
		}
		allTags, allManifests := plan.split()
		tags, manifests = tags+int64(len(allTags)), manifests+int64(len(allManifests))
		listed = append(listed, plan.names(name)...)
	}
	next.Previewed, next.Tags, next.Manifests, next.Remove = true, tags, manifests, listed[:min(len(listed), listedRemovals)]
	return nil
}

// cleanUp removes what the rules say, and counts into run what is gone.
func (r *RegistryReconciler) cleanUp(ctx context.Context, held retained, run *registryv1.RegistryRetentionRun) error {
	// The collector reads the repositories that this changes.
	if r.Exclusive != nil {
		r.Exclusive.RLock()
		defer r.Exclusive.RUnlock()
	}
	ctx, cancel := context.WithTimeout(ctx, retentionPass)
	defer cancel()
	repositories, err := r.scanner.Contents(ctx, held.bucket, held.tree, "")
	if err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(repositories)) {
		// Only whether there may be something to do: removeHeld plans again.
		plan, err := planRetention(*held.registry.Spec.Retention, repositories[name], nil, r.now())
		if err != nil {
			return err
		}
		for done := plan.empty(); !done; {
			if done, err = r.removeHeld(ctx, held, name, run); err != nil {
				return fmt.Errorf("repository %s: %w", name, err)
			}
		}
	}
	return nil
}

// mayRemove reads again what forbids a cleanup, which can have changed since
// it started.
func (r *RegistryReconciler) mayRemove(ctx context.Context, registry *registryv1.Registry) error {
	var live registryv1.Registry
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(registry), &live); err != nil {
		return err
	}
	var namespace corev1.Namespace
	if err := r.Client.Get(ctx, client.ObjectKey{Name: registry.Namespace}, &namespace); err != nil {
		return err
	}
	if live.UID != registry.UID || !live.DeletionTimestamp.IsZero() || !namespace.DeletionTimestamp.IsZero() || commonv1.Suspended(&namespace) ||
		live.Spec.Retention == nil || rulesOf(live.Spec.Retention) != rulesOf(registry.Spec.Retention) {
		return errChanged
	}
	state, err := readCollection(ctx, cmp.Or[client.Reader](r.State, r.Client))
	if err != nil {
		return err
	}
	if state.Phase != phaseIdle {
		return errCollecting
	}
	return nil
}

// removeHeld removes from one repository while no manifest is pushed to the
// Registry. It plans from what it reads then. done says that nothing is left.
func (r *RegistryReconciler) removeHeld(ctx context.Context, held retained, name string, run *registryv1.RegistryRetentionRun) (done bool, err error) {
	if err := r.mayRemove(ctx, held.registry); err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, retentionHold)
	defer cancel()
	namespace := held.registry.Status.Path
	busy, release, err := held.bucket.Guard(ctx, retentionScope(namespace), pushScope(namespace))
	if err != nil {
		return false, err
	}
	defer release()
	if busy {
		return false, errPushRuns
	}
	read, err := r.scanner.Contents(ctx, held.bucket, held.tree, name)
	if err != nil {
		return false, err
	}
	contents := read[name]
	used, err := r.usedFor(ctx, held.registry)
	if err != nil {
		return false, err
	}
	plan, err := planRetention(*held.registry.Spec.Retention, contents, used, r.now())
	if err != nil || plan.empty() {
		return err == nil, err
	}
	repository := namespace + "/" + name
	bearer, err := r.deleteToken(ctx, namespace, repository)
	if err != nil {
		return false, err
	}
	removed := 0
	drop := func(reference, shown string, count *int64) error {
		gone, err := r.deleteManifest(ctx, bearer, repository, reference)
		if err != nil || !gone {
			return err
		}
		removed++
		*count++
		if len(run.Removed) < listedRemovals {
			run.Removed = append(run.Removed, shown)
		}
		return nil
	}
	dropTag := func(tag string) error {
		logf.FromContext(ctx).Info("retention removes a tag", "repository", repository, "tag", tag, "digest", contents.Tags[tag].Digest)
		return drop(tag, name+":"+tag, &run.RemovedTags)
	}
	dropManifest := func(digest string) error {
		// Deleting a manifest removes its tags. No push goes through the gate
		// now; this sees a tag that was written around it.
		times, err := held.bucket.TagTimes(ctx, held.tree, name)
		if err != nil {
			return err
		}
		for tag, written := range times {
			if link, known := contents.Tags[tag]; !known || !link.Written.Equal(written) || link.Digest == digest {
				return fmt.Errorf("the tag %s changed during the cleanup", tag)
			}
		}
		logf.FromContext(ctx).Info("retention removes a manifest", "repository", repository, "digest", digest)
		return drop(digest, name+"@"+digest, &run.RemovedManifests)
	}
	for _, tag := range plan.tags[:min(len(plan.tags), retentionBatch)] {
		if err := dropTag(tag); err != nil {
			return false, err
		}
	}
	for _, group := range plan.groups {
		// A group is not split over two batches, between which the rules can
		// change.
		if removed >= retentionBatch {
			break
		}
		for _, reference := range group {
			remove := dropTag
			if strings.Contains(reference, ":") {
				remove = dropManifest
			}
			if err := remove(reference); err != nil {
				return false, err
			}
		}
	}
	if removed == 0 {
		return false, errors.New("the registry does not have what the bucket holds")
	}
	return false, nil
}

// deleteToken signs a token that may delete from one repository and nothing
// else. It lives for a minute and goes only to the gate. The key is the one of
// the token service, which the operator makes.
func (r *RegistryReconciler) deleteToken(ctx context.Context, namespace, repository string) (string, error) {
	var keys corev1.Secret
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: KeysSecret}, &keys); err != nil {
		return "", err
	}
	seed := keys.Data[KeyCurrent]
	if len(seed) != ed25519.SeedSize {
		return "", errors.New("the registry token key is not ready")
	}
	issuer, err := token.NewIssuer(TokenIssuer, Service, ed25519.NewKeyFromSeed(seed))
	if err != nil {
		return "", err
	}
	response, err := issuer.Issue(retentionSubject, Service, []string{"repository:" + repository + ":delete"}, token.Only(namespace, token.PermissionManage))
	return response.Token, err
}

// deleteManifest removes a tag, or a manifest by its digest. gone is false
// when the registry did not have it.
func (r *RegistryReconciler) deleteManifest(ctx context.Context, bearer, repository, reference string) (gone bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, cmp.Or(r.Gate, gateAddress)+"/v2/"+repository+"/manifests/"+reference, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	response, err := gateClient.Do(req)
	if err != nil {
		return false, err
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusAccepted:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	}
	answer, _ := io.ReadAll(io.LimitReader(response.Body, 1<<10))
	return false, fmt.Errorf("delete %s of %s: HTTP %d %s", reference, repository, response.StatusCode, answer)
}
