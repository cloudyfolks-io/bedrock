package account

import (
	"net/http"
	"slices"
	"unicode/utf8"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/httpjson"
	"github.com/cloudyfolks-io/bedrock/internal/authn/secret"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const maxDescription = 256

type tokenBody struct {
	Description string             `json:"description"`
	Grants      []iamv1.TokenGrant `json:"grants"`
	ExpiresAt   *metav1.Time       `json:"expiresAt"`
}

type tokenView struct {
	ID          string             `json:"id"`
	Description string             `json:"description"`
	Grants      []iamv1.TokenGrant `json:"grants"`
	ExpiresAt   *metav1.Time       `json:"expiresAt"`
	LastUsed    *metav1.Time       `json:"lastUsed"`
}

func NewToken(user string, description string, grants []iamv1.TokenGrant, expiresAt *metav1.Time, token string) iamv1.APIToken {
	name := secret.SHA256Hex(token)
	return iamv1.APIToken{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: release.SystemNamespace,
			Labels:    map[string]string{commonv1.LabelKind: "APIToken", commonv1.LabelName: name[:63]},
		},
		Spec: iamv1.APITokenSpec{
			UserRef:     user,
			Grants:      slices.Clone(grants),
			ExpiresAt:   copyTime(expiresAt),
			Description: description,
		},
	}
}

func createToken(w http.ResponseWriter, r *http.Request, deps Deps, who caller) {
	body, err := httpjson.Decode[tokenBody](w, r)
	if err != nil {
		httpjson.WriteDecodeError(w, err)
		return
	}
	if utf8.RuneCountInString(body.Description) > maxDescription || !validGrants(body.Grants) {
		httpjson.WriteError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if body.ExpiresAt != nil && !body.ExpiresAt.After(deps.Clock()) {
		httpjson.WriteError(w, http.StatusBadRequest, "invalid_expiry")
		return
	}
	if len(body.Grants) > 0 {
		held, err := holdsGrants(r.Context(), deps, who.user.Name, body.Grants)
		if err != nil {
			internal(w, r, err)
			return
		}
		if !held {
			httpjson.WriteError(w, http.StatusBadRequest, "grant_not_held")
			return
		}
	}
	token, err := secret.NewAPIToken(deps.Random)
	if err != nil {
		internal(w, r, err)
		return
	}
	object := NewToken(who.user.Name, body.Description, body.Grants, body.ExpiresAt, token)
	if err := deps.Client.Create(r.Context(), &object, client.FieldOwner(iamv1.AuthnFieldManager)); err != nil {
		internal(w, r, err)
		return
	}
	httpjson.Write(w, http.StatusCreated, map[string]string{"id": object.Name, "token": token})
}

func listTokens(w http.ResponseWriter, r *http.Request, deps Deps, who caller) {
	var tokens iamv1.APITokenList
	if err := deps.Client.List(r.Context(), &tokens, client.InNamespace(release.SystemNamespace), client.MatchingFields{"spec.userRef": who.user.Name}); err != nil {
		internal(w, r, err)
		return
	}
	httpjson.Write(w, http.StatusOK, viewTokens(tokens.Items))
}

func revokeToken(w http.ResponseWriter, r *http.Request, deps Deps, who caller) {
	id := r.PathValue("id")
	if !validID(id) {
		httpjson.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	var token iamv1.APIToken
	err := deps.Client.Get(r.Context(), clientKey(id), &token)
	switch {
	case apierrors.IsNotFound(err), err == nil && token.Spec.UserRef != who.user.Name:
		httpjson.WriteError(w, http.StatusNotFound, "not_found")
		return
	case err != nil:
		internal(w, r, err)
		return
	}
	if err := client.IgnoreNotFound(deps.Client.Delete(r.Context(), &token)); err != nil {
		internal(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func viewTokens(tokens []iamv1.APIToken) []tokenView {
	views := make([]tokenView, 0, len(tokens))
	for _, token := range tokens {
		views = append(views, tokenView{
			ID:          token.Name,
			Description: token.Spec.Description,
			Grants:      append([]iamv1.TokenGrant{}, token.Spec.Grants...),
			ExpiresAt:   token.Spec.ExpiresAt,
			LastUsed:    token.Status.LastUsed,
		})
	}
	return views
}

func copyTime(value *metav1.Time) *metav1.Time {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}
