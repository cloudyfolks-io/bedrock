package images

import (
	"context"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/internal/hostruntime"
)

// syncRegistryCA keeps the CA of the hosted registry next to the images that
// come from it, and tells whether the subject is one of them.
func syncRegistryCA(ctx context.Context, c client.Client, s Subject) (bool, error) {
	registry, ca, err := hostruntime.HostedRegistry(ctx, c)
	if err != nil {
		return false, err
	}
	if ca == "" {
		return false, removeCA(ctx, c, s.Namespace, RegistryCAConfigMap)
	}
	source := s.Spec.Source.Registry
	if source == nil {
		return false, nil
	}
	if host, _, _ := strings.Cut(source.Image, "/"); !strings.EqualFold(host, registry) {
		return false, nil
	}
	return true, applyCA(ctx, c, s.Namespace, RegistryCAConfigMap, ca)
}
