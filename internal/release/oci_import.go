package release

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

type importObject struct {
	desc     v1.Descriptor
	manifest remote.Taggable
	blob     v1.Layer
}

// ImportVerifiedOCI imports a privately retained, authenticated Buildx layout by
// digest. This slice requires an explicit anonymous transport and has no CLI or
// workflow caller. The verifier must admit the whole staged artifact first.
func ImportVerifiedOCI(ctx context.Context, source string, target name.Digest, wire http.RoundTripper) error {
	expected, err := v1.NewHash(target.DigestStr())
	if err != nil || expected.Algorithm != "sha256" || wire == nil {
		return fmt.Errorf("OCI import requires a SHA-256 destination and an explicit transport")
	}
	objects, err := importObjects(source, expected)
	if err != nil {
		return err
	}
	repo := target.Context()
	options := []remote.Option{
		remote.WithAuth(authn.Anonymous),
		remote.WithTransport(importTransport{repo, wire}),
		remote.WithReferrersTagFallback(false),
	}
	pull, err := remote.NewPuller(options...)
	if err != nil {
		return err
	}
	var missing []importObject
	for _, object := range objects {
		ref := repo.Digest(object.desc.Digest.String())
		found, err := object.readBack(ctx, pull, ref)
		if err != nil {
			return fmt.Errorf("check OCI destination %s: %w", ref, err)
		}
		if !found {
			missing = append(missing, object)
		}
	}
	push, err := remote.NewPusher(options...)
	if err != nil {
		return err
	}
	for _, object := range missing {
		ref := repo.Digest(object.desc.Digest.String())
		if object.blob != nil {
			err = push.Upload(ctx, repo, object.blob)
		} else {
			// Put uses the exact RawManifest. Push/WriteIndex can skip the
			// entire dependency graph when the index already exists.
			err = push.Put(ctx, ref, object.manifest)
		}
		if err != nil {
			return fmt.Errorf("upload OCI object %s: %w", ref, err)
		}
		found, err := object.readBack(ctx, pull, ref)
		if err != nil {
			return fmt.Errorf("verify uploaded OCI object %s: %w", ref, err)
		}
		if !found {
			return fmt.Errorf("uploaded OCI object %s is missing", ref)
		}
	}
	return nil
}

func importObjects(source string, expected v1.Hash) ([]importObject, error) {
	if err := requireOCILayout(source); err != nil {
		return nil, err
	}
	root, err := layout.ImageIndexFromPath(source)
	if err != nil {
		return nil, err
	}
	wrapper, err := root.IndexManifest()
	if err != nil {
		return nil, err
	}
	if len(wrapper.Manifests) != 1 || wrapper.Manifests[0].Digest != expected {
		return nil, fmt.Errorf("Buildx layout does not reference the expected OCI index %s", expected)
	}
	index, err := root.ImageIndex(expected)
	if err != nil {
		return nil, err
	}
	top, err := describe(index)
	if err != nil {
		return nil, err
	}
	doc, err := index.IndexManifest()
	if err != nil {
		return nil, err
	}
	if top.Digest != expected || top.Size != wrapper.Manifests[0].Size || top.MediaType != types.OCIImageIndex ||
		doc.MediaType != types.OCIImageIndex || doc.Subject != nil || len(doc.Manifests) != 2 {
		return nil, fmt.Errorf("invalid canonical OCI index %s", expected)
	}
	var blobs, manifests []importObject
	architectures := map[string]bool{"amd64": true, "arm64": true}
	seen := map[v1.Hash]bool{}
	for _, child := range doc.Manifests {
		platform := child.Platform
		if child.MediaType != types.OCIManifestSchema1 || platform == nil || platform.OS != "linux" ||
			!architectures[platform.Architecture] || child.Digest.Algorithm != "sha256" {
			return nil, fmt.Errorf("invalid staged OCI platform descriptor %s", child.Digest)
		}
		delete(architectures, platform.Architecture)
		image, err := index.Image(child.Digest)
		if err != nil {
			return nil, err
		}
		if err := checkLocalBlobs(source, image, *platform, child); err != nil {
			return nil, err
		}
		mf, err := image.Manifest()
		if err != nil {
			return nil, err
		}
		if mf.MediaType != types.OCIManifestSchema1 || mf.Subject != nil || len(mf.Layers) == 0 {
			return nil, fmt.Errorf("invalid staged OCI image manifest %s", child.Digest)
		}
		for _, desc := range append([]v1.Descriptor{mf.Config}, mf.Layers...) {
			if seen[desc.Digest] {
				continue
			}
			layer, err := image.LayerByDigest(desc.Digest)
			if err != nil {
				return nil, err
			}
			seen[desc.Digest] = true
			blobs = append(blobs, importObject{desc: desc, blob: layer})
		}
		manifests = append(manifests, importObject{desc: child, manifest: image})
	}
	return append(append(blobs, manifests...), importObject{desc: top, manifest: index}), nil
}

func (o importObject) readBack(ctx context.Context, pull *remote.Puller, ref name.Digest) (bool, error) {
	err := o.compareRemote(ctx, pull, ref)
	var failure *transport.Error
	if errors.As(err, &failure) && failure.StatusCode == http.StatusNotFound {
		return false, nil
	}
	return err == nil, err
}

func (o importObject) compareRemote(ctx context.Context, pull *remote.Puller, ref name.Digest) error {
	if o.manifest != nil {
		got, err := pull.Get(ctx, ref)
		if err != nil {
			return err
		}
		raw, err := o.manifest.RawManifest()
		if err != nil {
			return err
		}
		if got.MediaType != o.desc.MediaType || !bytes.Equal(got.Manifest, raw) {
			return fmt.Errorf("OCI manifest read-back media type or bytes mismatch")
		}
		return nil
	}
	layer, err := pull.Layer(ctx, ref)
	if err != nil {
		return err
	}
	body, err := layer.Compressed()
	if err != nil {
		return err
	}
	defer body.Close()
	// The pinned reader checks the digest at EOF; read at most one excess byte.
	size, err := io.Copy(io.Discard, io.LimitReader(body, o.desc.Size+1))
	if err != nil {
		return err
	}
	if size != o.desc.Size {
		return fmt.Errorf("OCI blob read-back size mismatch")
	}
	return nil
}

type importTransport struct {
	repo name.Repository
	wire http.RoundTripper
}

func (t importTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	route, ownRepo := strings.CutPrefix(req.URL.Path, "/v2/"+t.repo.RepositoryStr()+"/")
	registryPing := req.Method == http.MethodGet && req.URL.Path == "/v2/"
	if req.URL.Host != t.repo.RegistryStr() || req.URL.Scheme != t.repo.Scheme() ||
		req.URL.User != nil || req.Header.Get("Authorization") != "" ||
		(!registryPing && (!ownRepo || !importRoute(req.Method, route))) {
		return nil, fmt.Errorf("request outside anonymous digest-only OCI import")
	}
	return t.wire.RoundTrip(req)
}

func importRoute(method, route string) bool {
	manifest, isManifest := strings.CutPrefix(route, "manifests/sha256:")
	blob, isBlob := strings.CutPrefix(route, "blobs/sha256:")
	upload, isUpload := strings.CutPrefix(route, "blobs/uploads/")
	switch method {
	case http.MethodGet:
		return (isManifest && validImageDigest(manifest)) || (isBlob && validImageDigest(blob))
	case http.MethodHead:
		return isBlob && validImageDigest(blob)
	case http.MethodPost:
		return route == "blobs/uploads/"
	case http.MethodPut:
		if isManifest {
			return validImageDigest(manifest)
		}
		fallthrough
	case http.MethodPatch:
		return isUpload && upload != "" && !strings.Contains(upload, "/")
	}
	return false
}
