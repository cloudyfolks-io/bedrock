// etcd-preload ingests and unpacks the sealed fixture before publishing aliases.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/images/archive"
	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/opencontainers/go-digest"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sys/unix"
)

const (
	repository = "quay.io/k0sproject/etcd"
	tag        = repository + ":v3.7.1"
	socket     = "/run/k0s/containerd.sock"
)

type aliasStore interface {
	Get(context.Context, string) (images.Image, error)
	Create(context.Context, images.Image) (images.Image, error)
}

func checkAlias(ctx context.Context, store aliasStore, name string, target oci.Descriptor, optional bool) (digest.Digest, error) {
	image, err := store.Get(ctx, name)
	if optional && errdefs.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if image.Target.Digest != target.Digest || (target.Size != 0 &&
		(image.Target.Size != target.Size || image.Target.MediaType != target.MediaType)) {
		return "", fmt.Errorf("conflicting etcd image reference: %s", name)
	}
	return image.Target.Digest, nil
}

func publish(ctx context.Context, store aliasStore, target oci.Descriptor) (digest.Digest, digest.Digest, error) {
	source := repository + "@" + target.Digest.String()
	for _, name := range []string{source, tag} {
		_, err := store.Create(ctx, images.Image{Name: name, Target: target})
		if errdefs.IsAlreadyExists(err) {
			_, err = checkAlias(ctx, store, name, target, false)
		}
		if err != nil {
			return "", "", err
		}
	}
	sourceDigest, err := checkAlias(ctx, store, source, target, false)
	if err != nil {
		return "", "", err
	}
	tagDigest, err := checkAlias(ctx, store, tag, target, false)
	return sourceDigest, tagDigest, err
}

func jsonBlob(ctx context.Context, store content.Store, desc oci.Descriptor, value any) error {
	if desc.Size <= 0 || desc.Size > 1024*1024 || desc.Digest.Validate() != nil || desc.Digest.Algorithm() != digest.SHA256 {
		return errors.New("invalid OCI metadata descriptor")
	}
	raw, err := content.ReadBlob(ctx, store, desc)
	if err != nil {
		return err
	}
	if int64(len(raw)) != desc.Size || digest.FromBytes(raw) != desc.Digest {
		return errors.New("OCI metadata differs from its descriptor")
	}
	return json.Unmarshal(raw, value)
}

func importManifest(ctx context.Context, store content.Store, tar io.Reader, manifest, config digest.Digest) (oci.Descriptor, error) {
	// ImportIndex only ingests blobs; Client.Import also updates named images.
	indexDesc, err := archive.ImportIndex(ctx, store, tar)
	if err != nil {
		return oci.Descriptor{}, err
	}
	var index oci.Index
	if err := jsonBlob(ctx, store, indexDesc, &index); err != nil {
		return oci.Descriptor{}, err
	}
	if index.SchemaVersion != 2 || len(index.Manifests) != 1 {
		return oci.Descriptor{}, errors.New("supplemental archive does not contain one manifest")
	}
	entry := index.Manifests[0]
	if entry.Digest != manifest || !images.IsManifestType(entry.MediaType) {
		return oci.Descriptor{}, errors.New("supplemental archive differs from the approved manifest")
	}
	target := oci.Descriptor{MediaType: entry.MediaType, Digest: manifest, Size: entry.Size}
	var doc oci.Manifest
	if err := jsonBlob(ctx, store, target, &doc); err != nil {
		return oci.Descriptor{}, err
	}
	if doc.Config.Digest != config {
		return oci.Descriptor{}, errors.New("manifest config differs from its approval pin")
	}
	var imageConfig oci.Image
	if err := jsonBlob(ctx, store, doc.Config, &imageConfig); err != nil {
		return oci.Descriptor{}, err
	}
	if imageConfig.OS != "linux" || imageConfig.Architecture != "amd64" || imageConfig.Variant != "" {
		return oci.Descriptor{}, errors.New("supplemental manifest is not Linux/amd64")
	}
	return target, nil
}

func checkUID(ctx context.Context, uid string) error {
	command := exec.CommandContext(ctx, "/usr/local/bin/k0s", "kubectl", "--kubeconfig=/var/lib/k0s/pki/admin.conf",
		"--request-timeout=15s", "get", "namespace", "kube-system", "-o", "jsonpath={.metadata.uid}")
	raw, err := command.Output()
	if err != nil || uid == "" || strings.TrimSpace(string(raw)) != uid {
		return errors.New("kube-system UID differs from the approved guest")
	}
	return nil
}

func run(ctx context.Context, path, archiveHash string, manifest, config digest.Digest, uid string) error {
	if os.Geteuid() != 0 || manifest.Validate() != nil || manifest.Algorithm() != digest.SHA256 ||
		config.Validate() != nil || config.Algorithm() != digest.SHA256 || !filepath.IsAbs(path) ||
		filepath.Clean(path) != path || filepath.Base(path) != "supplemental-etcd.tar" {
		return errors.New("invalid supplemental guest or image pins")
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > 16*1024*1024*1024 {
		return errors.New("supplemental archive is not a bounded regular file")
	}
	if err := archiveMount(file); err != nil {
		return err
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil || fmt.Sprintf("%x", hash.Sum(nil)) != archiveHash {
		return errors.New("supplemental archive differs from its approval pin")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := archiveMount(file); err != nil {
		return err
	}
	if err := checkUID(ctx, uid); err != nil {
		return err
	}
	client, err := containerd.New(socket, containerd.WithDefaultNamespace("k8s.io"))
	if err != nil {
		return err
	}
	defer client.Close()
	store := client.ImageService()
	for _, name := range []string{repository + "@" + manifest.String(), tag} {
		if _, err := checkAlias(ctx, store, name, oci.Descriptor{Digest: manifest}, true); err != nil {
			return err
		}
	}
	ctx, release, err := client.WithLease(ctx)
	if err != nil {
		return err
	}
	defer release(ctx)
	contentStore := client.ContentStore()
	target, err := importManifest(ctx, contentStore, file, manifest, config)
	if err != nil {
		return err
	}
	if err := images.Walk(ctx, images.SetChildrenLabels(contentStore, images.ChildrenHandler(contentStore)), target); err != nil {
		return err
	}
	platform := platforms.OnlyStrict(oci.Platform{OS: "linux", Architecture: "amd64"})
	image := containerd.NewImageWithPlatform(client, images.Image{Target: target}, platform)
	if err := image.Unpack(ctx, ""); err != nil {
		return err
	}
	if ready, err := image.IsUnpacked(ctx, ""); err != nil || !ready {
		return errors.New("approved manifest is not unpacked")
	}
	if err := checkUID(ctx, uid); err != nil {
		return err
	}
	sourceDigest, tagDigest, err := publish(ctx, store, target)
	if err != nil {
		return err
	}
	fmt.Println(sourceDigest, tagDigest)
	return nil
}

func main() {
	if len(os.Args) != 6 {
		fmt.Fprintln(os.Stderr, "expected supplemental archive, SHA-256, manifest, config and guest UID")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	if err := run(ctx, os.Args[1], os.Args[2], digest.Digest(os.Args[3]), digest.Digest(os.Args[4]), os.Args[5]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
