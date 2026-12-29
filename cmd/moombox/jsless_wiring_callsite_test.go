package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"
)

// TestJSLessRankingIsWiredToTheSolver pins owner decision 4's one production
// wire: initServices hands the PlayerAPI the solver's solvability predicate,
// ytService.PlayerAPI.SetJSChallengeSolvable(helper.solver.ChallengesSolvable),
// after the YouTube helper is built (owner ruling RV-16: false only while no
// script worker can be started, or for a player that nobody can solve). With
// no hook the PlayerAPI ranks as if the player JS were solvable, so without
// this line every extraction keeps the healthy ranking while nobody can answer
// a player — no visionos-first ranking, no "some formats may be missing" Warn
// — and every behavioural test stays green, because internal/youtube's tests
// install the hook themselves. This package cannot drive initServices, so
// the call's presence and position are what is checked, as
// profiledir_verdict_callsite_test.go checks its call.
//
// Mutants: the call deleted (the "never" fatal); handed anything but the
// solver's ChallengesSolvable — a constant, a method of something else (the
// argument check); hoisted above the helper's construction, or moved out of
// initServices' top level (the order check, or the "never" fatal).
func TestJSLessRankingIsWiredToTheSolver(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "services.go", nil, 0)
	if err != nil {
		t.Fatalf("parse services.go: %v", err)
	}

	var body *ast.BlockStmt
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Name.Name == "initServices" && fn.Body != nil {
			body = fn.Body
		}
	}
	if body == nil {
		t.Fatal("services.go has no initServices with a body — re-anchor this test rather than deleting it")
	}

	builtIdx, wiredIdx := -1, -1
	var arg string
	for i, stmt := range body.List {
		switch s := stmt.(type) {
		case *ast.AssignStmt:
			if len(s.Lhs) == 2 && types.ExprString(s.Lhs[0]) == "helper" && len(s.Rhs) == 1 {
				if call, ok := s.Rhs[0].(*ast.CallExpr); ok && types.ExprString(call.Fun) == "newYouTubeHelper" {
					builtIdx = i
				}
			}
		case *ast.ExprStmt:
			call, ok := s.X.(*ast.CallExpr)
			if ok && types.ExprString(call.Fun) == "ytService.PlayerAPI.SetJSChallengeSolvable" {
				wiredIdx = i
				if len(call.Args) == 1 {
					arg = types.ExprString(call.Args[0])
				}
			}
		}
	}

	if builtIdx < 0 {
		t.Fatal("initServices no longer builds helper with newYouTubeHelper at its top level — " +
			"the wiring this test exists for cannot be checked")
	}
	if wiredIdx < 0 {
		t.Fatal("initServices never calls ytService.PlayerAPI.SetJSChallengeSolvable: with no hook every " +
			"extraction ranks as if the player JS were solvable, so a player nobody can answer never " +
			"turns on the JS-less ranking (owner decision 4)")
	}
	if arg != "helper.solver.ChallengesSolvable" {
		t.Errorf("SetJSChallengeSolvable is handed %q, want helper.solver.ChallengesSolvable — the solver's one "+
			"predicate for whether the player can be answered (RV-16)", arg)
	}
	if wiredIdx < builtIdx {
		t.Errorf("SetJSChallengeSolvable is called at statement %d, before helper is built at %d",
			wiredIdx, builtIdx)
	}
}
