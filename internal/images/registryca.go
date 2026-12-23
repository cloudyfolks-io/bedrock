package images

import (
	"context"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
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
	if !imageOf(s.Spec, registry) {
		return false, nil
	}
	return true, applyCA(ctx, c, s.Namespace, RegistryCAConfigMap, ca)
}

// fromHostedRegistry asks the Setting, not the list of CAs: with a public
// certificate the list is empty.
func fromHostedRegistry(ctx context.Context, c client.Reader, spec computev1.ImageSpec) (bool, error) {
	registry, err := settingValue(ctx, c, settingRegistryHost)
	if err != nil {
		return false, err
	}
	return imageOf(spec, registry), nil
}

func imageOf(spec computev1.ImageSpec, registry string) bool {
	if registry == "" || spec.Source.Registry == nil {
		return false
	}
	host, _, _ := strings.Cut(spec.Source.Registry.Image, "/")
	return strings.EqualFold(host, registry)
}
