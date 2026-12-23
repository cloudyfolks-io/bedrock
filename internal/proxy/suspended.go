package proxy

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

// suspensionAllows says whether the suspension of a project leaves user the
// right to attributes. It mirrors the admission policy of suspended projects,
// which the API server cannot apply to what the proxy does for a user.
func suspensionAllows(ctx context.Context, privileged client.Client, user string, groups []string, onBehalf bool, attributes []authorizationv1.ResourceAttributes) (bool, error) {
	if !strings.HasPrefix(user, iamv1.AuthnPrefix) {
		return true, nil
	}
	for _, one := range attributes {
		if one.Namespace == "" || openWhileSuspended(one) {
			continue
		}
		var namespace corev1.Namespace
		err := privileged.Get(ctx, client.ObjectKey{Name: one.Namespace}, &namespace)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		if namespace.Labels[commonv1.LabelSuspended] != "true" {
			continue
		}
		if onBehalf {
			return false, nil
		}
		return userMay(ctx, privileged, user, groups, []authorizationv1.ResourceAttributes{{Verb: iamv1.VerbSuspend, Group: iamv1.GroupVersion.Group, Resource: "projects"}})
	}
	return true, nil
}

// openWhileSuspended says whether attributes only read: objects, logs and the
// list of snapshots. The right to impersonate stays, because the right of the
// impersonated user is reviewed on its own.
func openWhileSuspended(attributes authorizationv1.ResourceAttributes) bool {
	if attributes.Verb == "impersonate" {
		return true
	}
	return slices.Contains([]string{"get", "list", "watch"}, attributes.Verb) && slices.Contains([]string{"", "log", "logs", "snapshot"}, attributes.Subresource)
}

func actsOnBehalf(as rest.ImpersonationConfig) bool {
	for key := range as.Extra {
		if name, err := url.PathUnescape(key); err == nil && name == iamv1.ExtraOnBehalfOf {
			return true
		}
	}
	return false
}

// requestActsOnBehalf says whether the headers of a request name a customer.
func requestActsOnBehalf(header http.Header) bool {
	return actsOnBehalf(impersonationOf(header))
}
