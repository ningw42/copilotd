package shim_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const internalPath = "github.com/ningw42/copilotd/internal/"

// Check all production sources, including files for other platforms. The
// shared shimtest probes cannot be hidden behind Go's internal visibility.
func TestShimProductionImports(t *testing.T) {
	files := token.NewFileSet()
	for _, root := range []string{"../../cmd", "..", "../../scripts"} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(files, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			// Until #325, the bridge is for registry assembly only, not a
			// second authoring interface. Check references, including aliases.
			if filepath.ToSlash(path) != "../shimregistry/registry.go" {
				ast.PreorderStack(file, nil, func(node ast.Node, stack []ast.Node) bool {
					id, ok := node.(*ast.Ident)
					if !ok || id.Name != "WithLegacyMessagesMeter" {
						return true
					}
					if fn, ok := stack[len(stack)-1].(*ast.FuncDecl); !ok || fn.Name != id {
						t.Errorf("%s: only the canonical registry may use %s", files.Position(id.Pos()), id.Name)
					}
					return true
				})
			}
			for _, spec := range file.Imports {
				name, err := strconv.Unquote(spec.Path.Value)
				if err != nil {
					return err
				}
				if forbiddenShimImport(filepath.ToSlash(path), name) {
					t.Errorf("%s: forbidden production import %s", path, name)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func forbiddenShimImport(file, name string) bool {
	if name == internalPath+"shim/shimtest" {
		return true
	}
	// Keep concrete features and registry assembly out of both Forwarders,
	// the framework and protocol adapters, even through a helper package.
	switch name {
	case internalPath + "modeloverride", internalPath + "usagemeter":
		return path.Dir(file) != "../shimregistry"
	case internalPath + "shimregistry":
		return path.Dir(file) != "../../cmd/copilotd"
	}
	if strings.HasPrefix(file, "../modeloverride/") {
		return name != "context" && !strings.HasPrefix(name, internalPath+"protocol/")
	}
	if strings.HasPrefix(file, "../usagemeter/") {
		// Only the protocol contracts and the meter's policy dependencies.
		switch name {
		case "context", "time", internalPath + "logging", internalPath + "usage",
			internalPath + "protocol/messages", internalPath + "protocol/responses":
			return false
		}
		return true
	}
	if strings.HasPrefix(file, "../protocol/") {
		// Protocol contracts consume semantic values, never features, wire
		// helpers, or the Forwarders. The wire package is under shim/.
		dep, _, _ := strings.Cut(strings.TrimPrefix(name, internalPath), "/")
		switch dep {
		case "shim", "forward", "wsforward":
			return true
		}
	}
	return false
}
