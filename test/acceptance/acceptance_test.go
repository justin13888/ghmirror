// Package acceptance holds `mise run acceptance:check`: the acceptance
// criteria of docs/spec/12-acceptance.md and the tests named after them
// are the same set.
package acceptance

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

const (
	root   = "../.."
	spec   = root + "/docs/spec/12-acceptance.md"
	prefix = "TestAcceptance_"
)

// criterion is a row of the spec's table: `| ID | Criterion |`.
var criterion = regexp.MustCompile(`(?m)^\| *([A-Z][A-Za-z0-9]*) *\|.+\|\s*$`)

// criteria returns the IDs in the spec.
func criteria(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(spec)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range criterion.FindAllStringSubmatch(string(data), -1) {
		if m[1] != "ID" {
			ids = append(ids, m[1])
		}
	}
	if len(ids) == 0 {
		t.Fatalf("%s: no criteria found; the table's form changed", spec)
	}
	return ids
}

// isTest reports whether decl is a test function: top-level, no receiver,
// one parameter of type *testing.T.
func isTest(decl *ast.FuncDecl) bool {
	if decl.Recv != nil || decl.Type.Results != nil || len(decl.Type.Params.List) != 1 {
		return false
	}
	star, ok := decl.Type.Params.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "T"
}

// skipsUnconditionally reports whether a test function skips itself whatever
// happens: a call of Skip, Skipf or SkipNow on its parameter that is a
// statement of the function body itself, not inside an `if` or any other
// block. Such a test has the name of a criterion and tests nothing.
func skipsUnconditionally(fn *ast.FuncDecl) bool {
	if fn.Body == nil || len(fn.Type.Params.List[0].Names) != 1 {
		return false
	}
	param := fn.Type.Params.List[0].Names[0].Name
	for _, stmt := range fn.Body.List {
		expr, ok := stmt.(*ast.ExprStmt)
		if !ok {
			continue
		}
		call, ok := expr.X.(*ast.CallExpr)
		if !ok {
			continue
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			continue
		}
		recv, ok := sel.X.(*ast.Ident)
		if ok && recv.Name == param && (sel.Sel.Name == "Skip" || sel.Sel.Name == "Skipf" || sel.Sel.Name == "SkipNow") {
			return true
		}
	}
	return false
}

// tests returns, for every TestAcceptance_<ID> function in the module, the
// files that define it. Files are parsed one by one, so build tags do not
// hide any.
func tests(t *testing.T) map[string][]string {
	t.Helper()
	found := map[string][]string{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if path != root && (strings.HasPrefix(name, ".") || name == "testdata" || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || !strings.HasPrefix(fn.Name.Name, prefix) {
				continue
			}
			rel, _ := filepath.Rel(root, path)
			if !isTest(fn) {
				t.Errorf("%s: %s is not a test function (func(*testing.T))", rel, fn.Name.Name)
				continue
			}
			if skipsUnconditionally(fn) {
				t.Errorf("%s: %s skips itself unconditionally: a criterion with a skipped test is not tested", rel, fn.Name.Name)
			}
			id := strings.TrimPrefix(fn.Name.Name, prefix)
			found[id] = append(found[id], filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// Every criterion has a test of exactly its name, every test so named
// belongs to a criterion, and none of them skips itself unconditionally.
// The mapping is logged (go test -v).
func TestAcceptanceCriteriaAndTestsAreTheSameSet(t *testing.T) {
	ids, found := criteria(t), tests(t)
	inSpec := map[string]bool{}
	for _, id := range ids {
		if inSpec[id] {
			t.Errorf("%s lists %s twice", spec, id)
		}
		inSpec[id] = true
		files := found[id]
		if len(files) == 0 {
			t.Errorf("criterion %s has no test: no function named %s%s in any _test.go file", id, prefix, id)
			continue
		}
		t.Logf("%-22s %s", id, strings.Join(files, ", "))
	}
	var extra []string
	for id := range found {
		if !inSpec[id] {
			extra = append(extra, id)
		}
	}
	sort.Strings(extra)
	for _, id := range extra {
		t.Errorf("%s%s (%s) names no criterion in %s", prefix, id, strings.Join(found[id], ", "), spec)
	}
}

func TestUnconditionalSkipIsRecognised(t *testing.T) {
	for body, want := range map[string]bool{
		`t.Skip("later")`:                                    true,
		`t.Helper(); t.Skipf("blocked on %d", 22)`:           true,
		`e := newEnv(t); t.SkipNow(); e.run()`:               true,
		`if testing.Short() { t.Skip("slow") }; run(t)`:      false,
		`if os.Geteuid() == 0 { t.Skip("root") }`:            false,
		`t.Run("sub", func(t *testing.T) { t.Skip("sub") })`: false,
		`other.Skip("not the test")`:                         false,
		`run(t)`:                                             false,
	} {
		src := "package p\nfunc TestAcceptance_X(t *testing.T) { " + body + " }"
		file, err := parser.ParseFile(token.NewFileSet(), "x_test.go", src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		fn, ok := file.Decls[0].(*ast.FuncDecl)
		if !ok || !isTest(fn) {
			t.Fatalf("%s: not parsed as a test", body)
		}
		if got := skipsUnconditionally(fn); got != want {
			t.Errorf("skipsUnconditionally(%s) = %v, want %v", body, got, want)
		}
	}
}
