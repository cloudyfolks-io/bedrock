package registry

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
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
	"k8s.io/apimachinery/pkg/types"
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
//
// Every login may pull through a RegistryMirror that is open to all. One
// with a login of its upstream that it does not share is for who may update
// it.
//
// In a suspended project a robot has no login, and a user who may not suspend
// projects gets pull at most.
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

// ownedPath is the repository namespace of a Registry. The controller sets the
// path only after it saw nothing under it in the bucket, so before that the
// login reaches nothing that was left there.
func ownedPath(registry *registryv1.Registry) string {
	if !registry.DeletionTimestamp.IsZero() || registry.Status.Path != registry.Namespace+"/"+registry.Name {
		return ""
	}
	return registry.Status.Path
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
	suspended, err := d.suspended(ctx, namespace)
	if err != nil {
		return tokenserver.Identity{}, err
	}
	if suspended {
		return tokenserver.Identity{}, tokenserver.ErrUnauthenticated
	}

	var registry registryv1.Registry
	err = d.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: credential.Spec.RegistryRef.Name}, &registry)
	if err != nil && !apierrors.IsNotFound(err) {
		return tokenserver.Identity{}, err
	}
	owned := token.Only(ownedPath(&registry), credential.Spec.Permission)
	return tokenserver.Identity{
		Subject: RobotUsername(namespace, name),
		Authorize: func(repositoryNamespace string) (string, error) {
			if repositoryNamespace == SeedNamespace {
				return token.PermissionPull, nil
			}
			if mirrorName, ok := mirrorOf(repositoryNamespace); ok {
				mirror, err := d.Mirror(ctx, mirrorName)
				if err != nil || mirror == nil || !openToAll(mirror) {
					return "", err
				}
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
				admin, err := allowed(authorizationv1.ResourceAttributes{Group: platformv1.GroupVersion.Group, Resource: "addons", Name: addons.Registry, Verb: "update"})
				if err != nil {
					return "", err
				}
				if admin {
					return token.PermissionManage, nil
				}
				return token.PermissionPull, nil
			}
			if mirrorName, ok := mirrorOf(repositoryNamespace); ok {
				mirror, err := d.Mirror(ctx, mirrorName)
				if err != nil || mirror == nil {
					return "", err
				}
				if !openToAll(mirror) {
					may, err := allowed(authorizationv1.ResourceAttributes{Group: registryv1.GroupVersion.Group, Resource: "registrymirrors", Name: mirrorName, Verb: "update"})
					if err != nil || !may {
						return "", err
					}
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
					return d.whileSuspended(ctx, registry.Namespace, grant.permission, user, allowed)
				}
			}
			return "", nil
		},
	}, nil
}

// whileSuspended lowers permission to pull in a suspended project, unless the
// user may suspend projects and acts for no customer.
func (d *Directory) whileSuspended(ctx context.Context, namespace, permission string, user authenticationv1.UserInfo, allowed func(authorizationv1.ResourceAttributes) (bool, error)) (string, error) {
	suspended, err := d.suspended(ctx, namespace)
	if err != nil {
		return "", err
	}
	if !suspended {
		return permission, nil
	}
	if len(user.Extra[iamv1.ExtraOnBehalfOf]) == 0 {
		may, err := allowed(authorizationv1.ResourceAttributes{Group: iamv1.GroupVersion.Group, Resource: "projects", Verb: iamv1.VerbSuspend})
		if err != nil || may {
			return permission, err
		}
	}
	return token.PermissionPull, nil
}

func (d *Directory) suspended(ctx context.Context, namespace string) (bool, error) {
	var stored corev1.Namespace
	if err := d.Reader.Get(ctx, client.ObjectKey{Name: namespace}, &stored); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return stored.Labels[commonv1.LabelSuspended] == "true", nil
}

// Owner is the UID of the Registry that owns a repository namespace, empty
// when none does.
func (d *Directory) Owner(ctx context.Context, repositoryNamespace string) (types.UID, error) {
	registry, err := d.registryOf(ctx, repositoryNamespace)
	if err != nil || registry == nil {
		return "", err
	}
	return registry.UID, nil
}

// registryOf finds the Registry that owns a repository namespace.
func (d *Directory) registryOf(ctx context.Context, repositoryNamespace string) (*registryv1.Registry, error) {
	namespace, name, ok := strings.Cut(repositoryNamespace, "/")
	if !ok {
		return nil, nil
	}
	var registry registryv1.Registry
	if err := d.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &registry); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if ownedPath(&registry) != repositoryNamespace {
		return nil, nil
	}
	return &registry, nil
}

func mirrorOf(repositoryNamespace string) (string, bool) {
	return strings.CutPrefix(repositoryNamespace, mirrorsNamespace+"/")
}

// Mirror finds a RegistryMirror by name, nil when there is none.
func (d *Directory) Mirror(ctx context.Context, name string) (*registryv1.RegistryMirror, error) {
	var mirror registryv1.RegistryMirror
	if err := d.Reader.Get(ctx, client.ObjectKey{Name: name}, &mirror); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return &mirror, nil
}
