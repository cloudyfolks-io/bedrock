package proxy

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/httpjson"
)

func isBuildConfigInstantiate(plural, subresource string) bool {
	return plural == "buildconfigs" && subresource == "instantiate"
}

func hasImpersonationHeaders(headers http.Header) bool {
	for name := range headers {
		if strings.HasPrefix(strings.ToLower(name), "impersonate-") {
			return true
		}
	}
	return false
}

func instantiateBuildConfig(upstream *Upstream) SubresourceHandler {
	return func(ctx context.Context, privileged client.Client, key client.ObjectKey, w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			httpjson.WriteError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		if len(validation.IsDNS1123Label(key.Namespace)) != 0 || len(validation.IsDNS1123Subdomain(key.Name)) != 0 {
			httpjson.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		if r.URL.RawQuery != "" {
			httpjson.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		request, err := httpjson.Decode[struct {
			Name string `json:"name"`
		}](w, r)
		if err != nil {
			httpjson.WriteDecodeError(w, err)
			return
		}
		if len(request.Name) > 52 || len(validation.IsDNS1123Label(request.Name)) != 0 {
			httpjson.WriteError(w, http.StatusBadRequest, "invalid_build_name")
			return
		}

		caller, _ := CallerFrom(ctx)
		c, err := client.New(upstream.RESTConfig(caller.Token), client.Options{Scheme: privileged.Scheme(), Mapper: privileged.RESTMapper()})
		if err != nil {
			upstreamFailure(w, r, "build the caller's BuildConfig client", err)
			return
		}
		var config v1alpha1.BuildConfig
		if err := c.Get(ctx, key, &config); err != nil {
			writeBuildConfigError(w, r, err)
			return
		}
		if !config.DeletionTimestamp.IsZero() {
			httpjson.WriteError(w, http.StatusConflict, "build_config_deleting")
			return
		}
		build := &v1alpha1.Build{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: key.Namespace,
				Name:      request.Name,
				Annotations: map[string]string{
					"bedrock.cloudyfolks.io/build-config":            config.Name,
					"bedrock.cloudyfolks.io/build-config-uid":        string(config.UID),
					"bedrock.cloudyfolks.io/build-config-generation": strconv.FormatInt(config.Generation, 10),
				},
			},
			Spec: config.Spec,
		}
		if err := c.Create(ctx, build); err != nil {
			writeBuildConfigError(w, r, err)
			return
		}
		build.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("Build"))
		httpjson.Write(w, http.StatusCreated, build)
	}
}

func writeBuildConfigError(w http.ResponseWriter, r *http.Request, err error) {
	var status *apierrors.StatusError
	if errors.As(err, &status) && status.ErrStatus.Code >= 400 && status.ErrStatus.Code < 500 {
		httpjson.Write(w, int(status.ErrStatus.Code), status.ErrStatus)
		return
	}
	upstreamFailure(w, r, "instantiate the BuildConfig", err)
}
