package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/httpjson"
)

const (
	maxBuildNameLength    = 52
	generatedSuffixLength = 5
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
		if err != nil && !errors.Is(err, io.EOF) {
			httpjson.WriteDecodeError(w, err)
			return
		}
		if request.Name != "" && (len(request.Name) > maxBuildNameLength || len(validation.IsDNS1123Label(request.Name)) != 0) {
			httpjson.WriteError(w, http.StatusBadRequest, "invalid_build_name")
			return
		}

		caller, _ := CallerFrom(ctx)
		c, err := client.New(upstream.RESTConfig(caller.Token), client.Options{Scheme: privileged.Scheme(), Mapper: privileged.RESTMapper()})
		if err != nil {
			upstreamFailure(w, r, "build the caller's BuildConfig client", err)
			return
		}
		var config computev1.BuildConfig
		if err := c.Get(ctx, key, &config); err != nil {
			writeBuildConfigError(w, r, err)
			return
		}
		if !config.DeletionTimestamp.IsZero() {
			httpjson.WriteError(w, http.StatusConflict, "build_config_deleting")
			return
		}
		build := BuildFromConfig(config, request.Name)
		if err := c.Create(ctx, build); err != nil {
			writeBuildConfigError(w, r, err)
			return
		}
		build.SetGroupVersionKind(computev1.GroupVersion.WithKind("Build"))
		httpjson.Write(w, http.StatusCreated, build)
	}
}

// BuildFromConfig snapshots the recipe into a new Build. With no name the API
// server picks one from the name of the BuildConfig, so two starts at the same
// time never collide.
func BuildFromConfig(config computev1.BuildConfig, name string) *computev1.Build {
	build := &computev1.Build{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: config.Namespace,
			Name:      name,
			Labels:    map[string]string{computev1.LabelBuildConfig: config.Name},
			Annotations: map[string]string{
				computev1.LabelBuildConfig:                config.Name,
				computev1.AnnotationBuildConfigUID:        string(config.UID),
				computev1.AnnotationBuildConfigGeneration: strconv.FormatInt(config.Generation, 10),
			},
		},
		Spec: *config.Spec.BuildSpec.DeepCopy(),
	}
	if name == "" {
		build.GenerateName = generatedBuildPrefix(config.Name)
	}
	return build
}

func generatedBuildPrefix(config string) string {
	const room = maxBuildNameLength - generatedSuffixLength - 1
	if len(config) > room {
		config = strings.TrimRight(config[:room], "-.")
	}
	return config + "-"
}

func writeBuildConfigError(w http.ResponseWriter, r *http.Request, err error) {
	var status *apierrors.StatusError
	if errors.As(err, &status) && status.ErrStatus.Code >= 400 && status.ErrStatus.Code < 500 {
		httpjson.Write(w, int(status.ErrStatus.Code), status.ErrStatus)
		return
	}
	upstreamFailure(w, r, "instantiate the BuildConfig", err)
}
