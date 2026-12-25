package archtest

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

const modulePrefix = "github.com/Zzhihon/knowledge-graph/go/"

type fileImports struct {
	relPath string
	pkgDir  string
	imports []string
}

func goRootDir(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("failed to locate arch_test.go via runtime.Caller")
	}
	// .../go/internal/archtest/arch_test.go -> .../go
	return filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))
}

func scanGoImports(t *testing.T, goRoot string) []fileImports {
	t.Helper()
	fset := token.NewFileSet()
	var results []fileImports

	err := filepath.WalkDir(goRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "vendor" || name == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse imports of %s: %v", path, err)
		}
		rel, err := filepath.Rel(goRoot, path)
		if err != nil {
			t.Fatalf("rel path for %s: %v", path, err)
		}
		rel = filepath.ToSlash(rel)
		pkgDir := filepath.ToSlash(filepath.Dir(rel))

		var imps []string
		for _, spec := range f.Imports {
			unquoted, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatalf("unquote import %s in %s: %v", spec.Path.Value, rel, err)
			}
			imps = append(imps, unquoted)
		}
		results = append(results, fileImports{
			relPath: rel,
			pkgDir:  pkgDir,
			imports: imps,
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", goRoot, err)
	}
	if len(results) == 0 {
		t.Fatalf("expected Go source files under %s, found 0", goRoot)
	}
	return results
}

func TestPureGoNoCGoOrMattnSQLite(t *testing.T) {
	files := scanGoImports(t, goRootDir(t))
	for _, f := range files {
		for _, imp := range f.imports {
			if imp == "C" {
				t.Errorf("CGo import \"C\" forbidden in pure-Go module: %s", f.relPath)
			}
			if imp == "github.com/mattn/go-sqlite3" || strings.HasPrefix(imp, "github.com/mattn/go-sqlite3/") {
				t.Errorf("mattn/go-sqlite3 forbidden (use modernc.org/sqlite): %s imports %q", f.relPath, imp)
			}
		}
	}
}

func TestCoreIsPureLeaf(t *testing.T) {
	files := scanGoImports(t, goRootDir(t))
	foundCore := false
	for _, f := range files {
		if f.pkgDir != "internal/core" && !strings.HasPrefix(f.pkgDir, "internal/core/") {
			continue
		}
		foundCore = true
		for _, imp := range f.imports {
			if !strings.HasPrefix(imp, modulePrefix) {
				continue
			}
			internalTarget := strings.TrimPrefix(imp, modulePrefix)
			if internalTarget != "internal/core" && !strings.HasPrefix(internalTarget, "internal/core/") {
				t.Errorf("leaf violation: %s (internal/core) must not import %q", f.relPath, internalTarget)
			}
		}
	}
	if !foundCore {
		t.Fatal("expected internal/core source files to be checked")
	}
}

func TestStoresOnlyImportCore(t *testing.T) {
	files := scanGoImports(t, goRootDir(t))
	foundStore := false
	for _, f := range files {
		if !strings.HasPrefix(f.pkgDir, "internal/store/") {
			continue
		}
		foundStore = true
		for _, imp := range f.imports {
			if !strings.HasPrefix(imp, modulePrefix) {
				continue
			}
			internalTarget := strings.TrimPrefix(imp, modulePrefix)
			if internalTarget == f.pkgDir {
				continue
			}
			if internalTarget != "internal/core" && !strings.HasPrefix(internalTarget, "internal/core/") {
				t.Errorf("store boundary violation: %s may only import internal/core, got %q", f.relPath, internalTarget)
			}
		}
	}
	if !foundStore {
		t.Fatal("expected internal/store/* source files to be checked")
	}
}

func TestMCPNeverImportsServer(t *testing.T) {
	files := scanGoImports(t, goRootDir(t))
	for _, f := range files {
		if f.pkgDir != "internal/mcp" && !strings.HasPrefix(f.pkgDir, "internal/mcp/") {
			continue
		}
		for _, imp := range f.imports {
			if !strings.HasPrefix(imp, modulePrefix) {
				continue
			}
			internalTarget := strings.TrimPrefix(imp, modulePrefix)
			if internalTarget == "internal/server" || strings.HasPrefix(internalTarget, "internal/server/") {
				t.Errorf("layer violation: %s (internal/mcp) must never import %q", f.relPath, internalTarget)
			}
		}
	}
}

func TestUtilityPackagesIndependentOfServerAndMCP(t *testing.T) {
	files := scanGoImports(t, goRootDir(t))
	checkedPkgs := map[string]bool{
		"internal/lint": false,
		"internal/ops":  false,
		"internal/eval": false,
	}
	for _, f := range files {
		matchedPkg := ""
		for pkg := range checkedPkgs {
			if f.pkgDir == pkg || strings.HasPrefix(f.pkgDir, pkg+"/") {
				matchedPkg = pkg
				checkedPkgs[pkg] = true
				break
			}
		}
		if matchedPkg == "" {
			continue
		}
		for _, imp := range f.imports {
			if !strings.HasPrefix(imp, modulePrefix) {
				continue
			}
			internalTarget := strings.TrimPrefix(imp, modulePrefix)
			if internalTarget == "internal/server" || strings.HasPrefix(internalTarget, "internal/server/") ||
				internalTarget == "internal/mcp" || strings.HasPrefix(internalTarget, "internal/mcp/") {
				t.Errorf("layer violation: %s (%s) must not import %q", f.relPath, matchedPkg, internalTarget)
			}
		}
	}
	for pkg, found := range checkedPkgs {
		if !found {
			t.Errorf("expected %s source files to be checked by archtest", pkg)
		}
	}
}
