package hostruntime

import (
	"context"
	"encoding/json"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// The Secret through which the operator tells which registries the hosts,
// the builds and the image imports must trust.
const (
	RegistriesSecret = "bedrock-host-registries"
	RegistriesKey    = "registries.json"
)

// Registries returns the registry entries that the operator asks for. A
// missing Secret asks for none.
func Registries(ctx context.Context, c client.Reader) ([]host.Mirror, error) {
	var secret corev1.Secret
	err := c.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: RegistriesSecret}, &secret)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var mirrors []host.Mirror
	if err := json.Unmarshal(secret.Data[RegistriesKey], &mirrors); err != nil {
		return nil, fmt.Errorf("secret %s/%s: %w", secret.Namespace, secret.Name, err)
	}
	return mirrors, nil
}

// HostedRegistry returns the host and the CA of the registry that needs one.
// Both are empty when none does.
func HostedRegistry(ctx context.Context, c client.Reader) (registry, ca string, err error) {
	mirrors, err := Registries(ctx, c)
	if err != nil {
		return "", "", err
	}
	for _, mirror := range mirrors {
		if mirror.Endpoint == "" && mirror.CA != "" {
			return mirror.Registry, mirror.CA, nil
		}
	}
	return "", "", nil
}
