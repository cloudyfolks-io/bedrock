package storagequota

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The reasons by which CDI reports a claim that the quota refuses.
const (
	reasonExceededQuota = "ErrExceededQuota"
	// The claim that CDI fills and then gives to the claim of the disk.
	reasonPrimeRefused = "ErrCreatingPVCPrime"
)

const temporaryNote = "; CDI fills a disk through a temporary claim of the same size, which counts too"

// Sentence says which storage quota refused a claim, from the message of the
// API server. The second value is false for any other message.
func Sentence(message string) (string, bool) {
	_, rest, found := strings.Cut(message, "exceeded quota: ")
	if !found {
		return "", false
	}
	_, rest, found = strings.Cut(rest, ", requested: ")
	if !found {
		return "", false
	}
	requested, rest, foundUsed := strings.Cut(rest, ", used: ")
	used, limited, foundLimit := strings.Cut(rest, ", limited: ")
	if !foundUsed || !foundLimit {
		return "", false
	}
	asked, usage, limits := amounts(requested), amounts(used), amounts(limited)
	names := make([]corev1.ResourceName, 0, len(asked))
	for name := range asked {
		names = append(names, name)
	}
	slices.Sort(names)
	// The limit of a type says more than the total.
	at := slices.IndexFunc(names, func(name corev1.ResourceName) bool { return TypeOfKey(name) != "" })
	if at < 0 {
		at = slices.Index(names, corev1.ResourceRequestsStorage)
	}
	if at < 0 {
		return "", false
	}
	name := names[at]
	return sentence(name, asked[name], usage[name], limits[name]), true
}

func amounts(list string) map[corev1.ResourceName]string {
	out := map[corev1.ResourceName]string{}
	for _, entry := range strings.Split(strings.TrimSpace(list), ",") {
		if name, value, found := strings.Cut(entry, "="); found {
			out[corev1.ResourceName(name)] = value
		}
	}
	return out
}

func sentence(name corev1.ResourceName, requested, used, limit string) string {
	subject := "the storage quota of the project"
	if volumeType := TypeOfKey(name); volumeType != "" {
		subject = fmt.Sprintf("the quota of the project for the volume type %q", volumeType)
	}
	return fmt.Sprintf("%s is too small: %s more are requested and %s of %s are used", subject, requested, used, limit)
}

// Room says why a project has no room for claims of a type that need more
// bytes, or nothing. It is for claims that another operator makes, whose
// refusal no object of the project shows.
func Room(quotas []corev1.ResourceQuota, volumeType string, need resource.Quantity) string {
	for _, name := range []corev1.ResourceName{Key(volumeType), corev1.ResourceRequestsStorage} {
		for _, quota := range quotas {
			hard, limited := quota.Status.Hard[name]
			if !limited {
				continue
			}
			used := quota.Status.Used[name]
			total := used.DeepCopy()
			total.Add(need)
			if total.Cmp(hard) > 0 {
				return sentence(name, need.String(), used.String(), hard.String())
			}
		}
	}
	return ""
}

// OfClaim says why the quota refuses the claim of a DataVolume or a temporary
// claim of CDI for it, or nothing. CDI reports the first on the DataVolume and
// the others in events of the claim.
func OfClaim(ctx context.Context, c client.Reader, dataVolume *unstructured.Unstructured) (string, error) {
	var claim corev1.PersistentVolumeClaim
	err := c.Get(ctx, client.ObjectKeyFromObject(dataVolume), &claim)
	if apierrors.IsNotFound(err) {
		return refusedDataVolume(dataVolume), nil
	}
	if err != nil || claim.Status.Phase == corev1.ClaimBound {
		return "", err
	}
	var events corev1.EventList
	if err := c.List(ctx, &events, client.InNamespace(claim.Namespace), client.MatchingFields{"involvedObject.kind": "PersistentVolumeClaim", "involvedObject.name": claim.Name}); err != nil {
		return "", err
	}
	for _, event := range events.Items {
		if event.InvolvedObject.UID != claim.UID || (event.Reason != reasonExceededQuota && event.Reason != reasonPrimeRefused) {
			continue
		}
		found, ok := Sentence(event.Message)
		if !ok {
			continue
		}
		// The event stays for an hour after CDI could make the claim.
		if name := refusedClaim(claim, event); name != "" {
			err := c.Get(ctx, client.ObjectKey{Namespace: claim.Namespace, Name: name}, &corev1.PersistentVolumeClaim{})
			if err == nil {
				continue
			}
			if !apierrors.IsNotFound(err) {
				return "", err
			}
		}
		return found + temporaryNote, nil
	}
	return "", nil
}

// refusedClaim is the name of the temporary claim that an event of claim is
// about, or empty when the event does not tell. CDI copies the events of its
// prime claim to claim with the name of the prime claim in front, and a scratch
// claim is one of those.
func refusedClaim(claim corev1.PersistentVolumeClaim, event corev1.Event) string {
	prime := "prime-" + string(claim.UID)
	switch {
	case event.Reason == reasonPrimeRefused:
		return prime
	case strings.HasPrefix(event.Message, "["+prime+"] : "):
		return prime + "-scratch"
	}
	return ""
}

func refusedDataVolume(dataVolume *unstructured.Unstructured) string {
	conditions, _, _ := unstructured.NestedSlice(dataVolume.Object, "status", "conditions")
	for _, item := range conditions {
		condition, _ := item.(map[string]any)
		if condition["reason"] != reasonExceededQuota {
			continue
		}
		message, _ := condition["message"].(string)
		if found, ok := Sentence(message); ok {
			return found
		}
	}
	return ""
}
