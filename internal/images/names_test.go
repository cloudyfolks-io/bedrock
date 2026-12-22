package images

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

func httpSpec(url string) computev1.ImageSpec {
	return computev1.ImageSpec{Source: computev1.ImageSource{HTTP: &computev1.ImageHTTPSource{URL: url}}}
}

func TestImportName(t *testing.T) {
	if got := ImportName("ubuntu"); got != "ubuntu-import" {
		t.Fatalf("name %q", got)
	}
}

func TestGoldenNameUsesTheDigest(t *testing.T) {
	a := GoldenName("ubuntu-24.04", "sha256:aaa")
	if a != GoldenName("ubuntu-24.04", "sha256:aaa") {
		t.Fatal("same digest must give the same name")
	}
	if a == GoldenName("ubuntu-24.04", "sha256:bbb") {
		t.Fatal("different digests must give different names")
	}
	if !strings.HasPrefix(a, "ubuntu-24.04-") || len(a) != len("ubuntu-24.04-")+12 {
		t.Fatalf("name %q", a)
	}
	if errs := validation.IsDNS1123Subdomain(a); len(errs) != 0 {
		t.Fatalf("name %q is invalid: %v", a, errs)
	}
}

func TestSourceHashChangesWithTheSource(t *testing.T) {
	base := httpSpec("https://example.com/a.qcow2")
	hash := SourceHash(base)
	if len(hash) != 16 {
		t.Fatalf("hash %q", hash)
	}

	otherURL := httpSpec("https://example.com/b.qcow2")
	bigger := base
	bigger.SizeGi = 20
	iso := base
	iso.Type = computev1.ImageTypeISO
	for name, spec := range map[string]computev1.ImageSpec{"url": otherURL, "size": bigger, "type": iso} {
		if SourceHash(spec) == hash {
			t.Fatalf("%s must change the hash", name)
		}
	}

	same := base
	same.OS = &computev1.ImageOS{Family: "rocky"}
	same.Type = computev1.ImageTypeDisk
	if SourceHash(same) != hash {
		t.Fatal("os and an explicit disk type must not change the hash")
	}
	registry := computev1.ImageSpec{Source: computev1.ImageSource{Registry: &computev1.ImageRegistrySource{Image: "r/i:1"}}}
	withRefresh := registry
	withRefresh.Refresh = &computev1.ImageRefresh{Schedule: "0 3 * * *"}
	if SourceHash(registry) != SourceHash(withRefresh) {
		t.Fatal("refresh must not change the hash")
	}
}

func TestSizeGiAndKeepDefaults(t *testing.T) {
	var spec computev1.ImageSpec
	if SizeGi(spec) != 10 || Keep(spec) != 3 {
		t.Fatalf("defaults %d %d", SizeGi(spec), Keep(spec))
	}
	spec.SizeGi = 20
	spec.Refresh = &computev1.ImageRefresh{Schedule: "0 3 * * *", Keep: 2}
	if SizeGi(spec) != 20 || Keep(spec) != 2 {
		t.Fatalf("explicit %d %d", SizeGi(spec), Keep(spec))
	}
	spec.Refresh.Keep = 0
	if Keep(spec) != 3 {
		t.Fatalf("keep %d", Keep(spec))
	}
}

func TestUsesCron(t *testing.T) {
	registry := computev1.ImageSpec{Source: computev1.ImageSource{Registry: &computev1.ImageRegistrySource{Image: "r/i:1"}}}
	if UsesCron(registry) {
		t.Fatal("a registry without refresh uses a DataVolume")
	}
	registry.Refresh = &computev1.ImageRefresh{Schedule: "0 3 * * *"}
	if !UsesCron(registry) {
		t.Fatal("a registry with a schedule uses a cron")
	}
	if UsesCron(httpSpec("https://example.com/a")) {
		t.Fatal("http never uses a cron")
	}
}

func TestReadOnlyAttach(t *testing.T) {
	if ReadOnlyAttach(computev1.ImageSpec{Type: computev1.ImageTypeDisk}) || !ReadOnlyAttach(computev1.ImageSpec{Type: computev1.ImageTypeISO}) {
		t.Fatal("only an ISO is attached read-only")
	}
}

func TestDataSourceKeys(t *testing.T) {
	img := computev1.Image{ObjectMeta: metav1.ObjectMeta{Name: "ubuntu", Namespace: "acme-web"}}
	if _, ok := DataSourceKeyOfImage(img); ok {
		t.Fatal("an image that is not Ready has no key")
	}
	img.Status.Phase = computev1.ImagePhaseReady
	if _, ok := DataSourceKeyOfImage(img); ok {
		t.Fatal("an image without a data source has no key")
	}
	img.Status.DataSource = "ubuntu"
	key, ok := DataSourceKeyOfImage(img)
	if !ok || key.Namespace != "acme-web" || key.Name != "ubuntu" {
		t.Fatalf("key %v %v", key, ok)
	}

	catalog := computev1.ClusterImage{ObjectMeta: metav1.ObjectMeta{Name: "ubuntu-24.04"}}
	catalog.Status.Phase = computev1.ImagePhaseReady
	catalog.Status.DataSource = "ubuntu-24.04"
	key, ok = DataSourceKeyOfClusterImage(catalog)
	if !ok || key.Namespace != "bedrock-images" || key.Name != "ubuntu-24.04" {
		t.Fatalf("key %v %v", key, ok)
	}
}

func TestGoldenNameOfFollowsTheSourceHash(t *testing.T) {
	small := ubuntuSubject(httpSpec("https://example.com/a.qcow2"))
	bigSpec := httpSpec("https://example.com/a.qcow2")
	bigSpec.SizeGi = 20
	big := ubuntuSubject(bigSpec)

	if goldenNameOf(small, "sha256:same") != goldenNameOf(small, "sha256:same") {
		t.Fatal("the same source and digest must give the same name")
	}
	if goldenNameOf(small, "sha256:same") == goldenNameOf(big, "sha256:same") {
		t.Fatal("the same digest with another source hash must take a new snapshot")
	}
}

func TestNamesOfAUUIDImageAreValid(t *testing.T) {
	const uuid = "0f8b2c1e-6d4a-4f35-9a7e-3b1c5d2e8f40"
	names := map[string]string{
		"catalog": uuid,
		"import":  ImportName(uuid),
		"golden":  GoldenName(uuid, "sha256:aaa"),
	}
	for kind, name := range names {
		if errs := validation.IsDNS1123Subdomain(name); len(errs) != 0 {
			t.Fatalf("%s name %q is invalid: %v", kind, name, errs)
		}
		if errs := validation.IsValidLabelValue(name); len(errs) != 0 {
			t.Fatalf("%s name %q is no valid label value: %v", kind, name, errs)
		}
	}
}
