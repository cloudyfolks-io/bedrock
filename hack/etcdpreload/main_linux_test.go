package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestImportUsesOnlyContentAndThePinnedManifest(t *testing.T) {
	raw := func(value any) []byte {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	config := raw(map[string]string{"os": "linux", "architecture": "amd64"})
	configDesc := oci.Descriptor{MediaType: oci.MediaTypeImageConfig, Digest: digest.FromBytes(config), Size: int64(len(config))}
	manifest := raw(map[string]any{"schemaVersion": 2, "config": configDesc})
	manifestDesc := oci.Descriptor{MediaType: oci.MediaTypeImageManifest, Digest: digest.FromBytes(manifest), Size: int64(len(manifest)),
		Annotations: map[string]string{images.AnnotationImageName: tag}}
	files := map[string][]byte{
		"oci-layout": []byte(`{"imageLayoutVersion":"1.0.0"}`),
		"index.json": raw(map[string]any{"schemaVersion": 2, "manifests": []oci.Descriptor{manifestDesc}}),
		"blobs/sha256/" + configDesc.Digest.Encoded():   config,
		"blobs/sha256/" + manifestDesc.Digest.Encoded(): manifest,
	}
	var tarBytes bytes.Buffer
	writer := tar.NewWriter(&tarBytes)
	for name, data := range files {
		if err := writer.WriteHeader(&tar.Header{Name: name, Mode: 0o400, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := local.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data := tarBytes.Bytes()
	target, err := importManifest(t.Context(), store, bytes.NewReader(data), manifestDesc.Digest, configDesc.Digest)
	if err != nil || target.Digest != manifestDesc.Digest || target.Size != manifestDesc.Size ||
		target.MediaType != manifestDesc.MediaType || len(target.Annotations) != 0 {
		t.Fatalf("unexpected descriptor: %+v, %v", target, err)
	}
	for _, pins := range [][2]digest.Digest{
		{digest.FromString("wrong manifest"), configDesc.Digest},
		{manifestDesc.Digest, digest.FromString("wrong config")},
	} {
		if _, err := importManifest(t.Context(), store, bytes.NewReader(data), pins[0], pins[1]); err == nil {
			t.Fatalf("accepted wrong pins: %v", pins)
		}
	}
}

type storeFixture struct {
	aliases      map[string]oci.Descriptor
	beforeCreate func(string)
	creates      []images.Image
}

func (s *storeFixture) Get(_ context.Context, name string) (images.Image, error) {
	target, ok := s.aliases[name]
	if !ok {
		return images.Image{}, errdefs.ErrNotFound
	}
	return images.Image{Name: name, Target: target}, nil
}

func (s *storeFixture) Create(_ context.Context, image images.Image) (images.Image, error) {
	s.creates = append(s.creates, image)
	s.beforeCreate(image.Name)
	if _, ok := s.aliases[image.Name]; ok {
		return images.Image{}, errdefs.ErrAlreadyExists
	}
	s.aliases[image.Name] = image.Target
	return image, nil
}

func TestPublishRefusesLateConflictsWithoutUpdatingAnAlias(t *testing.T) {
	target := oci.Descriptor{Digest: digest.FromString("manifest"), Size: 800, MediaType: oci.MediaTypeImageManifest}
	source := repository + "@" + target.Digest.String()
	wrong := target
	wrong.Digest = digest.FromString("racing manifest")
	wrongSize := target
	wrongSize.Size++
	for _, tt := range []struct {
		name          string
		when, replace string
		descriptor    oci.Descriptor
		creates       []string
	}{
		{"late digest alias", source, source, wrong, []string{source}},
		{"late tag", tag, tag, wrong, []string{source, tag}},
		{"same digest wrong descriptor", tag, tag, wrongSize, []string{source, tag}},
		{"source replacement during tag create", tag, source, wrong, []string{source, tag}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := &storeFixture{aliases: make(map[string]oci.Descriptor)}
			store.beforeCreate = func(name string) {
				if name == tt.when {
					store.aliases[tt.replace] = tt.descriptor
				}
			}
			for _, name := range []string{source, tag} {
				if _, err := checkAlias(t.Context(), store, name, target, true); err != nil {
					t.Fatal(err)
				}
			}
			_, _, err := publish(t.Context(), store, target)
			if err == nil || !strings.Contains(err.Error(), "conflicting etcd image reference") {
				t.Fatalf("unexpected result: %v", err)
			}
			var names []string
			for _, create := range store.creates {
				if create.Target.Digest != target.Digest || create.Target.Size != target.Size {
					t.Fatalf("published from a mutable alias: %+v", create)
				}
				names = append(names, create.Name)
			}
			if !slices.Equal(names, tt.creates) || store.aliases[tt.replace].Digest != tt.descriptor.Digest ||
				store.aliases[tt.replace].Size != tt.descriptor.Size {
				t.Fatalf("creates %v, aliases %v", names, store.aliases)
			}
			if tt.replace == source && tt.when == tag && store.aliases[tag].Digest != target.Digest {
				t.Fatal("source replacement changed the digest published at the tag")
			}
		})
	}
}

func TestPublishAcceptsIdenticalLateAliases(t *testing.T) {
	target := oci.Descriptor{Digest: digest.FromString("manifest"), Size: 800, MediaType: oci.MediaTypeImageManifest}
	store := &storeFixture{aliases: make(map[string]oci.Descriptor)}
	store.beforeCreate = func(name string) { store.aliases[name] = target }
	source, tagged, err := publish(t.Context(), store, target)
	if err != nil || source != target.Digest || tagged != target.Digest {
		t.Fatalf("unexpected readback %s %s: %v", source, tagged, err)
	}
}
