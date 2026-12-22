package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/host"
)

func TestJoinImagesHoldTheNodeUntilContainerdHasThem(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "run", "k0s"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, containerdSocket), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	refs := []string{"registry.example/fabric:v1.2.7", "quay.io/ceph/ceph:v19.2.3"}
	if err := host.WriteJoinImages(root, host.JoinImages{Images: refs, Missing: len(refs)}); err != nil {
		t.Fatal(err)
	}
	ls := "/usr/local/bin/k0s ctr --namespace k8s.io images ls --quiet"
	exec := &host.FakeExec{Responses: map[string]string{ls: "registry.example/fabric:v1.2.7\n"}}
	deps := Deps{Root: root, Exec: exec}

	cond := importsCondition(deps, 3)
	if len(cond) != 1 || cond[0].Status != "False" || cond[0].Reason != platformv1.ReasonImagesImporting || cond[0].Message != "2 of the 2 images of the joined bundle are not imported yet" {
		t.Fatalf("before the first check %+v", cond)
	}
	if err := checkJoinImages(context.Background(), deps); err != nil {
		t.Fatal(err)
	}
	if cond := importsCondition(deps, 3); len(cond) != 1 || cond[0].Message != "1 of the 2 images of the joined bundle are not imported yet" {
		t.Fatalf("one image imported %+v", cond)
	}

	exec.Responses[ls] = "registry.example/fabric:v1.2.7\nquay.io/ceph/ceph:v19.2.3\n"
	if err := checkJoinImages(context.Background(), deps); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := host.ReadJoinImages(root); found {
		t.Fatal("the list must go when containerd has every image")
	}
	if cond := importsCondition(deps, 3); len(cond) != 0 {
		t.Fatalf("after the import %+v", cond)
	}
}

func TestJoinImagesWithoutAPendingImportCallNothing(t *testing.T) {
	exec := &host.FakeExec{}
	if err := checkJoinImages(context.Background(), Deps{Root: t.TempDir(), Exec: exec}); err != nil || len(exec.Calls) > 0 {
		t.Fatalf("check = %v, calls %v", err, exec.Calls)
	}
}
