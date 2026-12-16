package main

import (
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// darwinTests lists the top-level TestDarwin* functions of the package in dir
// as `go test` would build it on darwin: the files are chosen by go/build for
// GOOS=darwin (so the *_darwin_test.go files and the darwin-tagged ones are
// in, whatever the host), then parsed. This is the set `go test -list
// TestDarwin` prints on a macOS runner, without needing one: the binary of
// another GOOS cannot be run to list itself.
func darwinTests(dir string) ([]string, error) {
	ctx := build.Default
	ctx.GOOS = "darwin"
	ctx.CgoEnabled = false
	pkg, err := ctx.ImportDir(dir, 0)
	if err != nil {
		return nil, err
	}
	var names []string
	fset := token.NewFileSet()
	for _, f := range pkg.TestGoFiles {
		file, err := parser.ParseFile(fset, filepath.Join(dir, f), nil, 0)
		if err != nil {
			return nil, err
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if ok && fn.Recv == nil && strings.HasPrefix(fn.Name.Name, prefix) {
				names = append(names, fn.Name.Name)
			}
		}
	}
	sort.Strings(names)
	return names, nil
}

var gateFlag = regexp.MustCompile(`-(require|allow-skip) (TestDarwin\w+)`)

// gated returns the names a workflow hands to darwingate with -require or
// -allow-skip: the two ways a TestDarwin test is accounted for.
func gated(workflow string) []string {
	var names []string
	for _, m := range gateFlag.FindAllStringSubmatch(workflow, -1) {
		names = append(names, m[2])
	}
	sort.Strings(names)
	return names
}

// diff reports what is in a and not in b, and the duplicates of a.
func diff(a, b []string) (only, dup []string) {
	in := map[string]bool{}
	for _, n := range b {
		in[n] = true
	}
	seen := map[string]bool{}
	for _, n := range a {
		if seen[n] {
			dup = append(dup, n)
		}
		seen[n] = true
		if !in[n] {
			only = append(only, n)
		}
	}
	return only, dup
}

// A new TestDarwin* test that nobody put in the workflow, or a name left in the
// workflow after its test went, must turn this red: the gate's -require list is
// hand-written, and a test missing from it would run, pass or fail unseen.
func TestWorkflowGatesEveryDarwinTest(t *testing.T) {
	root := filepath.Join("..", "..")
	// The emulated lanes run a cross-compiled test binary away from the
	// sources; the native lanes (which have go.mod beside the tree) judge it.
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Skipf("source tree not present (%v): judged on the native lanes", err)
	}
	listed, err := darwinTests(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) == 0 {
		t.Fatal("no TestDarwin* test found: the listing is broken, not the workflow")
	}
	wf, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	named := gated(string(wf))
	missing, dup := diff(listed, named)
	stale, dupNamed := diff(named, listed)
	if len(missing) > 0 {
		t.Errorf("TestDarwin tests the macOS lane does not name (-require or -allow-skip): %v", missing)
	}
	if len(stale) > 0 {
		t.Errorf("names in the macOS lane with no test: %v", stale)
	}
	if len(dup) > 0 || len(dupNamed) > 0 {
		t.Errorf("duplicates: tests %v, workflow %v", dup, dupNamed)
	}
}

func TestDiffBothDirections(t *testing.T) {
	only, dup := diff([]string{"A", "B", "B"}, []string{"A", "C"})
	if len(only) != 2 || only[0] != "B" || only[1] != "B" {
		t.Errorf("only = %v, want [B B]", only)
	}
	if len(dup) != 1 || dup[0] != "B" {
		t.Errorf("dup = %v, want [B]", dup)
	}
	only, _ = diff([]string{"A", "C"}, []string{"A", "B"})
	if len(only) != 1 || only[0] != "C" {
		t.Errorf("only = %v, want [C]", only)
	}
}

func TestGatedReadsBothFlags(t *testing.T) {
	got := gated("-allow-skip TestDarwinB=reason \\\n -require TestDarwinA \\\n -require NotOurs")
	if len(got) != 2 || got[0] != "TestDarwinA" || got[1] != "TestDarwinB" {
		t.Errorf("gated = %v", got)
	}
}
