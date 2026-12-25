package engine_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const modulePrefix = "github.com/brian-nunez/gh-dispatch/"

// allowedInternalImports locks the exact internal package dependency DAG.
// Any new package must be registered here explicitly.
var allowedInternalImports = map[string][]string{
	"cmd/gh-dispatch": {"internal/cli"},
	"internal/cli": {
		"internal/config",
		"internal/engine",
		"internal/github",
		"internal/harness",
		"internal/service",
		"internal/state",
	},
	"internal/config": {},
	"internal/engine": {
		"internal/config",
		"internal/github",
		"internal/harness",
		"internal/notify",
		"internal/state",
		"internal/worktree",
	},
	"internal/github":   {},
	"internal/harness":  {"internal/config", "internal/github"},
	"internal/notify":   {},
	"internal/service":  {},
	"internal/state":    {},
	"internal/worktree": {},
}

var allowedExecFiles = map[string]bool{
	"internal/github/client.go":     true,
	"internal/harness/harness.go":   true,
	"internal/notify/notify.go":     true,
	"internal/service/service.go":   true,
	"internal/worktree/worktree.go": true,
}

func repoRoot(t *testing.T) string {
	t.Helper()

	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("failed to resolve caller path")
	}

	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

func shouldSkipDir(name string) bool {
	return name == ".git" || name == ".tools" || name == "vendor"
}

func visitWalkEntry(
	t *testing.T,
	root, path string,
	d fs.DirEntry,
	includeTests bool,
	fset *token.FileSet,
	visit func(relPath string, fset *token.FileSet, f *ast.File),
) error {
	t.Helper()

	if d.IsDir() {
		if shouldSkipDir(d.Name()) {
			return filepath.SkipDir
		}

		return nil
	}

	if !strings.HasSuffix(path, ".go") ||
		(!includeTests && strings.HasSuffix(path, "_test.go")) {
		return nil
	}

	rel, relErr := filepath.Rel(root, path)
	if relErr != nil {
		return relErr
	}

	f, parseErr := parser.ParseFile(fset, path, nil, parser.ParseComments)
	if parseErr != nil {
		t.Fatalf("parse %s: %v", rel, parseErr)
	}

	visit(filepath.ToSlash(rel), fset, f)

	return nil
}

func walkGoFiles(
	t *testing.T,
	root string,
	includeTests bool,
	visit func(relPath string, fset *token.FileSet, f *ast.File),
) {
	t.Helper()

	fset := token.NewFileSet()

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		return visitWalkEntry(t, root, path, d, includeTests, fset, visit)
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}
}

func checkFileImports(t *testing.T, relPath, pkgDir string, allowed []string, f *ast.File) {
	t.Helper()

	for _, imp := range f.Imports {
		impPath := strings.Trim(imp.Path.Value, `"`)

		if impPath == "unsafe" {
			t.Errorf("%s imports forbidden package %q", relPath, impPath)
		}

		if impPath == "os/exec" && !allowedExecFiles[relPath] {
			t.Errorf("%s imports os/exec outside the allowed adapter file list", relPath)
		}

		if impPath == "flag" && !strings.HasPrefix(pkgDir, "internal/cli") {
			t.Errorf("%s imports flag outside internal/cli", relPath)
		}

		if target, ok := strings.CutPrefix(impPath, modulePrefix); ok {
			if !slices.Contains(allowed, target) {
				t.Errorf(
					"%s (%s) imports disallowed internal package %q (allowed: %v)",
					relPath,
					pkgDir,
					target,
					allowed,
				)
			}
		}
	}
}

func TestPackageArchitectureBoundaries(t *testing.T) {
	t.Parallel()

	root := repoRoot(t)
	seenPkgs := map[string]bool{}

	walkGoFiles(t, root, false, func(relPath string, _ *token.FileSet, f *ast.File) {
		pkgDir := filepath.ToSlash(filepath.Dir(relPath))
		seenPkgs[pkgDir] = true

		allowed, ok := allowedInternalImports[pkgDir]
		if !ok {
			t.Errorf(
				"unregistered production package %q (add it to allowedInternalImports)",
				pkgDir,
			)

			return
		}

		checkFileImports(t, relPath, pkgDir, allowed, f)
	})

	for pkg := range allowedInternalImports {
		if !seenPkgs[pkg] {
			t.Errorf("stale package %q in allowedInternalImports no longer exists", pkg)
		}
	}
}

func checkDisallowedSelector(
	t *testing.T,
	relPath string,
	fset *token.FileSet,
	sel *ast.SelectorExpr,
) {
	t.Helper()

	ident, ok := sel.X.(*ast.Ident)
	if !ok {
		return
	}

	pos := fset.Position(sel.Pos())

	switch ident.Name {
	case "fmt":
		if sel.Sel.Name == "Print" || sel.Sel.Name == "Printf" || sel.Sel.Name == "Println" {
			t.Errorf("%s:%d uses fmt.%s outside CLI/cmd", relPath, pos.Line, sel.Sel.Name)
		}
	case "os":
		if sel.Sel.Name == "Exit" || sel.Sel.Name == "Stdin" || sel.Sel.Name == "Stdout" ||
			sel.Sel.Name == "Stderr" {
			t.Errorf("%s:%d uses os.%s outside CLI/cmd", relPath, pos.Line, sel.Sel.Name)
		}
	case "log":
		t.Errorf("%s:%d uses stdlib log.%s outside CLI/cmd", relPath, pos.Line, sel.Sel.Name)
	}
}

func TestCoreHasNoUserIO(t *testing.T) {
	t.Parallel()

	root := repoRoot(t)
	walkGoFiles(t, root, false, func(relPath string, fset *token.FileSet, f *ast.File) {
		pkgDir := filepath.ToSlash(filepath.Dir(relPath))
		if pkgDir == "cmd/gh-dispatch" || pkgDir == "internal/cli" {
			return
		}

		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				checkDisallowedSelector(t, relPath, fset, sel)
			}

			return true
		})
	})
}

func TestNoNolintDirectives(t *testing.T) {
	t.Parallel()

	root := repoRoot(t)
	walkGoFiles(t, root, true, func(relPath string, fset *token.FileSet, f *ast.File) {
		for _, cg := range f.Comments {
			for _, c := range cg.List {
				trimmed := strings.TrimSpace(strings.TrimPrefix(c.Text, "//"))
				if strings.HasPrefix(trimmed, "nolint") {
					pos := fset.Position(c.Pos())
					t.Errorf(
						"%s:%d contains forbidden nolint directive: %s",
						relPath,
						pos.Line,
						c.Text,
					)
				}
			}
		}
	})
}
