package shim_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Transport probes have to be shared by tests in several packages until
// contraction. Unlike the bridge itself, a shared test package cannot be
// hidden behind Go's internal visibility. Forbid production imports even in
// files for platforms other than the test host.
func TestLegacyProbesAreOnlyImportedByTests(t *testing.T) {
	const probes = "github.com/ningw42/copilotd/internal/shim/shimtest"
	files := token.NewFileSet()
	for _, root := range []string{"../../cmd", "..", "../../scripts"} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(files, path, nil, parser.ImportsOnly)
			if err != nil {
				return err
			}
			for _, spec := range file.Imports {
				if name, err := strconv.Unquote(spec.Path.Value); err != nil || name == probes {
					t.Errorf("%s: forbidden production import %s", path, spec.Path.Value)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
