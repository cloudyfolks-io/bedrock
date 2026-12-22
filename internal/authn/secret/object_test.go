package secret

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

func TestSecretObjectLabelsAndOwner(t *testing.T) {
	owner := &iamv1.Credential{
		TypeMeta:   metav1.TypeMeta{APIVersion: iamv1.GroupVersion.String(), Kind: "Credential"},
		ObjectMeta: metav1.ObjectMeta{Name: "alice-totp", UID: "11111111-1111-1111-1111-111111111111"},
	}
	got := Object(owner, "alice-totp", map[string][]byte{"seed": []byte("seed-bytes")})
	if got.Namespace != "bedrock-system" {
		t.Fatalf("namespace = %q", got.Namespace)
	}
	if got.Labels[commonv1.LabelAuthn] != "true" {
		t.Fatalf("label %s = %q", commonv1.LabelAuthn, got.Labels[commonv1.LabelAuthn])
	}
	if got.Labels[commonv1.LabelKind] != "Credential" {
		t.Fatalf("label %s = %q", commonv1.LabelKind, got.Labels[commonv1.LabelKind])
	}
	if got.Labels[commonv1.LabelName] != "alice-totp" {
		t.Fatalf("label %s = %q", commonv1.LabelName, got.Labels[commonv1.LabelName])
	}
	if len(got.OwnerReferences) != 1 || got.OwnerReferences[0].UID != owner.UID {
		t.Fatalf("owner references = %+v", got.OwnerReferences)
	}
	if got.OwnerReferences[0].Kind != "Credential" || got.OwnerReferences[0].Controller == nil || !*got.OwnerReferences[0].Controller {
		t.Fatalf("owner reference must be a Credential controller reference, got %+v", got.OwnerReferences[0])
	}
	if string(got.Data["seed"]) != "seed-bytes" {
		t.Fatalf("data = %+v", got.Data)
	}
}

func TestObjectTruncatesALongOwnerNameLabel(t *testing.T) {
	longName := strings.Repeat("a", 60) + "-recovery"
	owner := &iamv1.Credential{
		TypeMeta:   metav1.TypeMeta{APIVersion: iamv1.GroupVersion.String(), Kind: "Credential"},
		ObjectMeta: metav1.ObjectMeta{Name: longName, UID: "11111111-1111-1111-1111-111111111111"},
	}
	got := Object(owner, longName, map[string][]byte{"codes": []byte("hash")})
	if len(got.Labels[commonv1.LabelName]) != 63 {
		t.Fatalf("label %s = %q, want 63 characters", commonv1.LabelName, got.Labels[commonv1.LabelName])
	}
	if got.Labels[commonv1.LabelName] != longName[:63] {
		t.Fatalf("label %s = %q, want the first 63 characters of %q", commonv1.LabelName, got.Labels[commonv1.LabelName], longName)
	}
}
