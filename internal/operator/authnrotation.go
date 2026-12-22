package operator

import (
	"context"
	"crypto/rand"
	"maps"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/apiserver"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// The bearer of the token review webhook changes together with a certificate
// renewal of the controllers. The webhook accepts the old and the new one
// until every controller has the new file, so the change needs no restart.

const (
	annotationWebhookTokenChanged = "bedrock.cloudyfolks.io/webhook-token-changed"
	webhookTokenMinAge            = 30 * 24 * time.Hour
	// webhookTokenSettle is longer than the minute in which kube-apiserver
	// reads the bearer file again.
	webhookTokenSettle = 5 * time.Minute
	webhookTokenCheck  = time.Minute
)

func (r *HostReconciler) reconcileWebhookToken(ctx context.Context, now time.Time) (time.Duration, error) {
	var token corev1.Secret
	err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: apiserver.TokenSecretName}, &token)
	if apierrors.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var hosts platformv1.HostList
	if err := r.APIReader.List(ctx, &hosts); err != nil {
		return 0, err
	}
	controllers := hostsWithRole(hosts.Items, platformv1.RoleControlPlane)
	if len(token.Data[WebhookPreviousTokenKey]) > 0 {
		return r.retirePreviousWebhookToken(ctx, token, controllers, now)
	}
	if !webhookTokenDue(token, controllers, now) {
		return 0, nil
	}
	return webhookTokenCheck, r.changeWebhookToken(ctx, token, now)
}

func webhookTokenDue(token corev1.Secret, controllers []platformv1.Host, now time.Time) bool {
	changed, err := time.Parse(time.RFC3339, token.Annotations[annotationWebhookTokenChanged])
	if err != nil {
		changed = token.CreationTimestamp.Time
	}
	return now.Sub(changed) >= webhookTokenMinAge && slices.ContainsFunc(controllers, func(host platformv1.Host) bool {
		return platformv1.CertificateRenewGrantFresh(host, now)
	})
}

func (r *HostReconciler) changeWebhookToken(ctx context.Context, token corev1.Secret, now time.Time) error {
	bearer, err := NewWebhookToken(rand.Reader)
	if err != nil {
		return err
	}
	next := token.DeepCopy()
	next.Data = maps.Clone(token.Data)
	next.Data[WebhookPreviousTokenKey] = token.Data[WebhookTokenKey]
	next.Data[WebhookTokenKey] = []byte(bearer)
	if next.Annotations == nil {
		next.Annotations = map[string]string{}
	}
	next.Annotations[annotationWebhookTokenChanged] = now.UTC().Format(time.RFC3339)
	return r.Client.Update(ctx, next, client.FieldOwner(platformv1.OperatorFieldManager))
}

func (r *HostReconciler) retirePreviousWebhookToken(ctx context.Context, token corev1.Secret, controllers []platformv1.Host, now time.Time) (time.Duration, error) {
	files, err := r.distributedAuthnFiles(ctx)
	if apierrors.IsNotFound(err) {
		return webhookTokenCheck, nil
	}
	if err != nil {
		return 0, err
	}
	if string(files[apiserver.TokenFile]) != string(token.Data[WebhookTokenKey]) || !everyControllerHolds(controllers, apiserver.Hash(files), now) {
		return webhookTokenCheck, nil
	}
	next := token.DeepCopy()
	delete(next.Data, WebhookPreviousTokenKey)
	return 0, r.Client.Update(ctx, next, client.FieldOwner(platformv1.OperatorFieldManager))
}

// distributedAuthnFiles reads what the agents write on the controllers.
func (r *HostReconciler) distributedAuthnFiles(ctx context.Context) (map[string][]byte, error) {
	var authentication corev1.ConfigMap
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: apiserver.ConfigMapName}, &authentication); err != nil {
		return nil, err
	}
	var webhook corev1.Secret
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: apiserver.SecretName}, &webhook); err != nil {
		return nil, err
	}
	return map[string][]byte{
		apiserver.AuthenticationFile: []byte(authentication.Data[apiserver.AuthenticationFile]),
		apiserver.TokenFile:          webhook.Data[apiserver.TokenFile],
		apiserver.WebhookFile:        webhook.Data[apiserver.WebhookFile],
	}, nil
}

func everyControllerHolds(controllers []platformv1.Host, hash string, now time.Time) bool {
	holds := func(host platformv1.Host) bool {
		status := host.Status.Authn
		return status != nil && status.Hash == hash && !status.WebhookRestartPending &&
			status.WrittenAt != nil && now.Sub(status.WrittenAt.Time) >= webhookTokenSettle
	}
	return len(controllers) > 0 && !slices.ContainsFunc(controllers, func(host platformv1.Host) bool { return !holds(host) })
}
