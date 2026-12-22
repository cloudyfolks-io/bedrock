package native

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"strings"

	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"

	authenticationv1 "k8s.io/api/authentication/v1"

	authorizationv1 "k8s.io/api/authorization/v1"

	corev1 "k8s.io/api/core/v1"

	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/registry/token"
	"github.com/cloudyfolks-io/bedrock/internal/registry/tokenserver"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Directory authenticates registry logins against the cluster.
//
// A login that starts with RobotPrefix is a RegistryCredential. Its password
// is checked against the digest that the controller keeps in the registry
// namespace, and it can use only the Registry that the credential names.
//
// Any other login is a Bedrock user or a ServiceAccount: the password is the
// bearer token that the API server accepts, and the username is ignored. The
// API server decides what the identity may do. Reading a Registry grants pull,
// updating it grants push, and deleting it grants delete.
type Directory struct {
	Reader  client.Reader
	Reviews client.Client
}

// A missing credential is compared against a digest that no password has, so
// that the answer takes the same path as a wrong password.
var absentVerifier = func() []byte {
	raw := make([]byte, sha256.Size)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}
	return raw
}()

func bindingOf(ctx context.Context, reader client.Reader, registry *registryv1.Registry) (token.Binding, error) {
	var namespace corev1.Namespace
	if err := reader.Get(ctx, client.ObjectKey{Name: registry.Namespace}, &namespace); err != nil {
		return token.Binding{}, err
	}
	return token.Binding{ProjectUID: string(namespace.UID), RegistryUID: string(registry.UID)}, nil
}

func (d *Directory) Authenticate(ctx context.Context, username, password string) (tokenserver.Identity, error) {
	if rest, robot := strings.CutPrefix(username, RobotPrefix); robot {
		return d.robot(ctx, rest, password)
	}
	return d.user(ctx, password)
}

func (d *Directory) robot(ctx context.Context, login, password string) (tokenserver.Identity, error) {
	presented := sha256.Sum256([]byte(password))
	stored := absentVerifier
	var credential registryv1.RegistryCredential
	namespace, name, wellFormed := strings.Cut(login, "+")
	if wellFormed && namespace != "" && name != "" {
		err := d.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &credential)
		if err != nil && !apierrors.IsNotFound(err) {
			return tokenserver.Identity{}, err
		}
		if err == nil && credential.DeletionTimestamp.IsZero() {
			var verifier corev1.Secret
			err := d.Reader.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: verifierName(string(credential.UID))}, &verifier)
			if err != nil && !apierrors.IsNotFound(err) {
				return tokenserver.Identity{}, err
			}
			if digest := verifier.Data[verifierKey]; err == nil && len(digest) == sha256.Size {
				stored = digest
			}
		}
	}
	// Both values are SHA-256 digests of the same length; the secret is random,
	// so a plain digest is a sufficient verifier.
	if subtle.ConstantTimeCompare(presented[:], stored) != 1 {
		return tokenserver.Identity{}, tokenserver.ErrUnauthenticated
	}

	owned := token.Authorizer(func(string) (string, error) { return "", nil })
	var registry registryv1.Registry
	err := d.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: credential.Spec.RegistryRef.Name}, &registry)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return tokenserver.Identity{}, err
	case registry.DeletionTimestamp.IsZero():
		binding, err := bindingOf(ctx, d.Reader, &registry)
		if err != nil {
			return tokenserver.Identity{}, err
		}
		owned = token.Only(binding, credential.Spec.Permission)
	}
	return tokenserver.Identity{
		Subject: RobotUsername(namespace, name),
		Authorize: func(repositoryNamespace string) (string, error) {
			if repositoryNamespace == SeedNamespace {
				return token.PermissionPull, nil
			}
			return owned(repositoryNamespace)
		},
	}, nil
}

func (d *Directory) user(ctx context.Context, bearer string) (tokenserver.Identity, error) {
	review := &authenticationv1.TokenReview{Spec: authenticationv1.TokenReviewSpec{Token: bearer}}
	if err := d.Reviews.Create(ctx, review); err != nil {
		return tokenserver.Identity{}, fmt.Errorf("review a registry login token: %w", err)
	}
	user := review.Status.User
	if !review.Status.Authenticated || review.Status.Error != "" || user.Username == "" {
		return tokenserver.Identity{}, tokenserver.ErrUnauthenticated
	}
	allowed := func(attributes authorizationv1.ResourceAttributes) (bool, error) {
		extra := map[string]authorizationv1.ExtraValue{}
		for key, values := range user.Extra {
			extra[key] = authorizationv1.ExtraValue(values)
		}
		access := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
			User: user.Username, UID: user.UID, Groups: user.Groups, Extra: extra,
			ResourceAttributes: &attributes,
		}}
		if err := d.Reviews.Create(ctx, access); err != nil {
			return false, fmt.Errorf("review registry access: %w", err)
		}
		return access.Status.Allowed && !access.Status.Denied, nil
	}
	return tokenserver.Identity{
		Subject: user.Username,
		Authorize: func(repositoryNamespace string) (string, error) {
			if repositoryNamespace == SeedNamespace {
				// Whoever may change the add-on may change the shared images.
				admin, err := allowed(authorizationv1.ResourceAttributes{Group: platformv1.GroupVersion.Group, Resource: "addons", Name: addons.RegistryNative, Verb: "update"})
				if err != nil {
					return "", err
				}
				if admin {
					return token.PermissionManage, nil
				}
				return token.PermissionPull, nil
			}
			registry, err := d.registryOf(ctx, repositoryNamespace)
			if err != nil || registry == nil {
				return "", err
			}
			for _, grant := range []struct{ verb, permission string }{
				{"delete", token.PermissionManage}, {"update", token.PermissionPushPull}, {"get", token.PermissionPull},
			} {
				ok, err := allowed(authorizationv1.ResourceAttributes{
					Group: registryv1.GroupVersion.Group, Resource: "registries", Namespace: registry.Namespace, Name: registry.Name, Verb: grant.verb,
				})
				if err != nil {
					return "", err
				}
				if ok {
					return grant.permission, nil
				}
			}
			return "", nil
		},
	}, nil
}

// registryOf finds the live Registry that owns a repository namespace. The
// label can be forged by whoever may edit a Registry, so each candidate is
// checked against the namespace that its own UIDs give.
func (d *Directory) registryOf(ctx context.Context, repositoryNamespace string) (*registryv1.Registry, error) {
	if !strings.HasPrefix(repositoryNamespace, "br-") {
		return nil, nil
	}
	var candidates registryv1.RegistryList
	if err := d.Reader.List(ctx, &candidates, client.MatchingLabels{LabelRepositoryNamespace: repositoryNamespace}); err != nil {
		return nil, err
	}
	for i := range candidates.Items {
		registry := &candidates.Items[i]
		if !registry.DeletionTimestamp.IsZero() {
			continue
		}
		binding, err := bindingOf(ctx, d.Reader, registry)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if binding.RepositoryNamespace() == repositoryNamespace {
			return registry, nil
		}
	}
	return nil, nil
}
