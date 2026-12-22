package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/policy"
	"github.com/cloudyfolks-io/bedrock/internal/authn/secret"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

var errEmptyBearer = errors.New("webhook bearer is empty")

const (
	touchInterval = time.Minute
	maxBody       = 1 << 20
)

func Handler(reader client.Reader, writer client.Client, clock func() time.Time, bearers func(context.Context) ([]string, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		wanted, err := bearers(r.Context())
		if err != nil {
			bearerUnavailable(w, r, err)
			return
		}
		if !slices.ContainsFunc(wanted, func(bearer string) bool { return bearer != "" }) {
			bearerUnavailable(w, r, errEmptyBearer)
			return
		}
		if !authorized(r.Header.Get("Authorization"), wanted) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var request authenticationv1.TokenReview
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&request); err != nil {
			http.Error(w, "invalid token review", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(authenticationv1.TokenReview{
			TypeMeta: metav1.TypeMeta{APIVersion: authenticationv1.SchemeGroupVersion.String(), Kind: "TokenReview"},
			Status:   lookup(r.Context(), reader, writer, request.Spec.Token, clock()),
		})
	})
}

func bearerUnavailable(w http.ResponseWriter, r *http.Request, err error) {
	slog.ErrorContext(r.Context(), "webhook bearer unavailable", "error", err)
	http.Error(w, "webhook bearer unavailable", http.StatusServiceUnavailable)
}

func Review(token iamv1.APIToken, user iamv1.User, groups []string, now time.Time) authenticationv1.TokenReviewStatus {
	if user.Name == "" || token.Spec.UserRef != user.Name || user.Spec.Disabled || expired(token.Spec.ExpiresAt, now) {
		return authenticationv1.TokenReviewStatus{}
	}
	return authenticationv1.TokenReviewStatus{
		Authenticated: true,
		User: authenticationv1.UserInfo{
			Username: iamv1.AuthnPrefix + user.Name,
			UID:      string(user.UID),
			Groups:   prefixed(groups),
		},
	}
}

func TouchDue(lastUsed *metav1.Time, now time.Time) bool {
	return lastUsed == nil || now.Sub(lastUsed.Time) >= touchInterval
}

func lookup(ctx context.Context, reader client.Reader, writer client.Client, token string, now time.Time) authenticationv1.TokenReviewStatus {
	if !secret.IsAPIToken(token) {
		return authenticationv1.TokenReviewStatus{}
	}
	var stored iamv1.APIToken
	if err := reader.Get(ctx, objectKey(secret.SHA256Hex(token)), &stored); err != nil {
		return authenticationv1.TokenReviewStatus{}
	}
	var user iamv1.User
	if err := reader.Get(ctx, objectKey(stored.Spec.UserRef), &user); err != nil {
		return authenticationv1.TokenReviewStatus{}
	}
	if refused, err := policy.CheckUpstream(ctx, reader, user, now); err != nil || refused {
		return authenticationv1.TokenReviewStatus{}
	}
	var groups iamv1.GroupList
	if err := reader.List(ctx, &groups, client.InNamespace(release.SystemNamespace)); err != nil {
		return authenticationv1.TokenReviewStatus{}
	}
	status := Review(stored, user, policy.EffectiveGroups(user, groups.Items), now)
	if status.Authenticated && TouchDue(stored.Status.LastUsed, now) {
		_ = touch(ctx, writer, stored.Name, now)
	}
	return status
}

func touch(ctx context.Context, writer client.Client, name string, now time.Time) error {
	used := metav1.NewTime(now)
	return ssa.ApplyStatus(ctx, writer, &iamv1.APIToken{
		TypeMeta:   metav1.TypeMeta{APIVersion: iamv1.GroupVersion.String(), Kind: "APIToken"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: release.SystemNamespace},
		Status:     iamv1.APITokenStatus{LastUsed: &used},
	}, iamv1.AuthnFieldManager)
}

func authorized(header string, wanted []string) bool {
	given, found := strings.CutPrefix(header, "Bearer ")
	return found && given != "" && slices.ContainsFunc(wanted, func(want string) bool { return secret.Equal(given, want) })
}

func expired(expiresAt *metav1.Time, now time.Time) bool {
	return expiresAt != nil && !now.Before(expiresAt.Time)
}

func prefixed(groups []string) []string {
	out := make([]string, 0, len(groups))
	for _, group := range groups {
		out = append(out, iamv1.AuthnPrefix+group)
	}
	slices.Sort(out)
	return out
}

func objectKey(name string) client.ObjectKey {
	return client.ObjectKey{Namespace: release.SystemNamespace, Name: name}
}
