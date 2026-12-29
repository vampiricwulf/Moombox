package main

import (
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

// The script worker is this program too. Everything that main does for Moombox
// reads flags, takes locks, opens files or starts a second process, and a worker
// must do none of it. No run of the program would show that a statement has moved in
// front, so this reads main itself.
func TestTheWorkerModeComesFirst(t *testing.T) {
	files := token.NewFileSet()
	file, err := parser.ParseFile(files, "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range file.Decls {
		f, ok := d.(*ast.FuncDecl)
		if !ok || f.Name.Name != "main" || len(f.Body.List) == 0 {
			continue
		}
		var first strings.Builder
		if err := format.Node(&first, files, f.Body.List[0]); err != nil {
			t.Fatal(err)
		}
		const want = "if jsworker.Requested(os.Args) {\n\tos.Exit(jsworker.Main(version, os.Args))\n}"
		if first.String() != want {
			t.Errorf("main begins with\n%s\nwant\n%s", first.String(), want)
		}
		return
	}
	t.Fatal("main.go has no function main with a statement in it")
}
