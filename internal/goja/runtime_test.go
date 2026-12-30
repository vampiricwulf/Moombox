package goja

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestGojaRunsInTestsOnly: the program runs scripts in the script worker and nowhere else
// (owner ruling RV-13, as amended). Only goja's parser may be used in it, which is a package
// of its own.
//
// Mutant: this package, or goja itself, imported by a file of the program.
func TestGojaRunsInTestsOnly(t *testing.T) {
	const module = "github.com/vampiricwulf/Moombox/"
	root := moduleRoot(t)
	forTests := []string{filepath.Join(root, "internal", "goja"), filepath.Join(root, "internal", "webtest")}
	engines := []string{"github.com/dop251/goja", module + "internal/goja", module + "internal/webtest"}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name := d.Name(); d.IsDir() {
			// Hidden folders are Git's and those of other worktrees.
			if path != root && (strings.HasPrefix(name, ".") || name == "references" || name == "node_modules") || slices.Contains(forTests, path) {
				return filepath.SkipDir
			}
			return nil
		} else if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, i := range file.Imports {
			if name, _ := strconv.Unquote(i.Path.Value); slices.Contains(engines, name) {
				t.Errorf("%s imports %s, which is for tests only: scripts run in the script worker", path, name)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// moduleRoot walks up from the package directory to the go.mod.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the package directory")
		}
		dir = parent
	}
}
