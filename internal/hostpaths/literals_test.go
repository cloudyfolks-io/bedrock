package hostpaths

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var hostPath = regexp.MustCompile(`(var/lib/(k0s|kubelet|bedrock|rook|node_exporter)|var/log/bedrock|etc/(k0s|bedrock|origin|cni|systemd|sysctl\.d|modules-load\.d|apparmor\.d)|run/(k0s|openvswitch|ovn)|usr/(local/bin|libexec)|k0s(controller|worker)|bedrock-(controller|worker)|bedrock-(agent|vip|volumes|tenant-legs)\.service|^bedrock-agent$|(systemctl [a-z-]+|journalctl -u) bedrock-agent)\b`)

// outsideHost are the declarations that name a path inside a container or a
// guest VM, or a name in Kubernetes that reads like a unit.
var outsideHost = map[string]bool{
	"api/platform/v1alpha1/host_types.go:AgentFieldManager": true,
	"internal/agent/ovnbackup.go:ovnBackups":                true,
	"internal/operator/fabric_raft.go:raftDatabases":        true,
	"internal/operator/ceph.go:rookConfFlag":                true,
	"internal/clusters/render.go:sqliteDataSource":          true,
	"internal/clusters/cloudinit.go:cloudInitTemplate":      true,
}

func TestHostPathsAreNamedOnlyInThisPackage(t *testing.T) {
	root := filepath.Join("..", "..")
	for _, top := range []string{"api", "cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if entry.Name() == "testdata" || entry.Name() == "hostpaths" || entry.Name() == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			name, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			source, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			found, err := offences(filepath.ToSlash(name), source)
			if err != nil {
				return err
			}
			for _, offence := range found {
				t.Errorf("%s: use internal/hostpaths", offence)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestGuardSeesHostNames(t *testing.T) {
	for _, c := range []struct {
		file, source string
		offends      bool
	}{
		{"a.go", `var a = "bedrock-controller"`, true},
		{"a.go", `var a = "bedrock-controller.service"`, true},
		{"a.go", `var a = "bedrock-worker.service"`, true},
		{"a.go", `var a = []string{"systemctl", "restart", "bedrock-agent"}`, true},
		{"a.go", `var a = "run systemctl restart bedrock-agent now"`, true},
		{"a.go", `var a = "/var/lib/" + "k0s"`, true},
		{"a.go", `var a = "bedrock-agent-backup-s3"`, false},
		{"internal/operator/ceph.go", `const rookConfFlag = "--conf=/var/lib/rook/" + namespace`, false},
		{"internal/operator/ceph.go", `const host = "/var/lib/rook/new-host-file"`, true},
		{"internal/clusters/render.go", `var host = "/var/lib/k0s/pki"`, true},
	} {
		found, err := offences(c.file, []byte("package a\n"+c.source))
		if err != nil {
			t.Fatal(err)
		}
		if (len(found) > 0) != c.offends {
			t.Errorf("%s: %s: found %q, want offence %t", c.file, c.source, found, c.offends)
		}
	}
}

// offences are the host names that the source of the file name spells out.
func offences(name string, source []byte) ([]string, error) {
	files := token.NewFileSet()
	file, err := parser.ParseFile(files, name, source, 0)
	if err != nil {
		return nil, err
	}
	var all []string
	ast.Inspect(file, func(node ast.Node) bool {
		if spec, ok := node.(*ast.ValueSpec); ok && outsideHost[name+":"+spec.Names[0].Name] {
			return false
		}
		for _, value := range literals(node) {
			if found := hostPath.FindString(value); found != "" {
				all = append(all, fmt.Sprintf("%s: %q names %s", files.Position(node.Pos()), value, found))
			}
		}
		return true
	})
	return all, nil
}

// literals are the string of a literal, and the path that neighbouring
// literals of a call or a list make, as in Join(root, "var", "lib", "k0s").
func literals(node ast.Node) []string {
	var parts []ast.Expr
	switch n := node.(type) {
	case *ast.BasicLit:
		if value, ok := text(n); ok {
			return []string{value}
		}
	case *ast.CallExpr:
		parts = n.Args
	case *ast.CompositeLit:
		parts = n.Elts
	case *ast.BinaryExpr:
		if value, ok := text(n); ok {
			return []string{value}
		}
	}
	var joined []string
	var run []string
	for _, part := range append(parts, nil) {
		if value, ok := text(part); ok {
			run = append(run, value)
			continue
		}
		if path := strings.Join(run, "/"); len(run) > 1 && !named(run) {
			joined = append(joined, path)
		}
		run = nil
	}
	return joined
}

// named says whether one literal of the run names a path by itself, which
// the literal reports.
func named(run []string) bool {
	for _, value := range run {
		if hostPath.MatchString(value) {
			return true
		}
	}
	return false
}

// text is the value of a string literal or of a concatenation of literals.
func text(expr ast.Expr) (string, bool) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		value, err := strconv.Unquote(e.Value)
		return value, err == nil
	case *ast.BinaryExpr:
		left, leftOK := text(e.X)
		right, rightOK := text(e.Y)
		return left + right, e.Op == token.ADD && leftOK && rightOK
	}
	return "", false
}
