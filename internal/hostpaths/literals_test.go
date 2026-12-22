package hostpaths

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var hostPath = regexp.MustCompile(`(var/lib/(k0s|kubelet|bedrock|rook|node_exporter)|var/log/bedrock|etc/(k0s|bedrock|origin|cni|systemd|sysctl\.d|modules-load\.d|apparmor\.d)|run/(k0s|openvswitch|ovn)|usr/(local/bin|libexec)|k0s(controller|worker)|bedrock-(agent|vip|volumes|tenant-legs)\.service)\b`)

// outsideHost are the paths inside a container or a guest VM.
var outsideHost = map[string]string{
	"internal/agent/ovnbackup.go":      "run/ovn",
	"internal/operator/fabric_raft.go": "run/ovn",
	"internal/operator/ceph.go":        "var/lib/rook",
	"internal/clusters/render.go":      "var/lib/k0s",
	"internal/clusters/cloudinit.go":   "etc/k0s",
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
			files := token.NewFileSet()
			file, err := parser.ParseFile(files, path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(file, func(node ast.Node) bool {
				for _, value := range literals(node) {
					found := hostPath.FindString(value)
					if found != "" && found != outsideHost[filepath.ToSlash(name)] {
						t.Errorf("%s: %q names %s: use internal/hostpaths", files.Position(node.Pos()), value, found)
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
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

func text(expr ast.Expr) (string, bool) {
	literal, ok := expr.(*ast.BasicLit)
	if !ok || literal.Kind != token.STRING {
		return "", false
	}
	value, err := strconv.Unquote(literal.Value)
	return value, err == nil
}
