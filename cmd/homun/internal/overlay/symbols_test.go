package overlay

import (
	"go/importer"
	"path/filepath"
	"testing"

	"golang.org/x/tools/go/packages"
)

// TestClosedWorldStdlibClassification verifies both directions of the closed-world policy:
//  1. Every exported symbol in Go's stdlib os and time packages is classified in the policy table.
//  2. Every symRewrite entry in the policy table actually exists in github.com/ironpark/homun/inject/{os,time},
//     and no stale/non-existent stdlib symbol keys linger in the tables.
func TestClosedWorldStdlibClassification(t *testing.T) {
	imp := importer.Default()

	checkStdlib := func(pkgPath string, table map[string]symbolAction) {
		t.Helper()
		pkg, err := imp.Import(pkgPath)
		if err != nil {
			t.Fatalf("import %q: %v", pkgPath, err)
		}
		scope := pkg.Scope()
		for _, name := range scope.Names() {
			obj := scope.Lookup(name)
			if obj == nil || !obj.Exported() {
				continue
			}
			if _, ok := table[name]; !ok {
				t.Errorf("%s.%s is exported in stdlib but missing from closed-world policy table", pkgPath, name)
			}
		}
		for name := range table {
			if obj := scope.Lookup(name); obj == nil || !obj.Exported() {
				t.Errorf("%s.%s is in policy table but not exported in stdlib", pkgPath, name)
			}
		}
	}

	checkStdlib("os", osSymbolPolicy)
	checkStdlib("time", timeSymbolPolicy)
	checkStdlib("sync", syncSymbolPolicy)

	// Verify reverse direction against local root module inject/{os,time} shims.
	rootDir, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	checkShim := func(relDir string, table map[string]symbolAction) {
		t.Helper()
		pkgs, err := packages.Load(&packages.Config{
			Mode: packages.NeedTypes | packages.NeedName,
			Dir:  rootDir,
		}, "./"+relDir)
		if err != nil || len(pkgs) != 1 || len(pkgs[0].Errors) > 0 {
			t.Fatalf("load shim ./%s: err=%v pkgs=%v", relDir, err, pkgs)
		}
		scope := pkgs[0].Types.Scope()
		for name, action := range table {
			if action != symRewrite {
				continue
			}
			if obj := scope.Lookup(name); obj == nil || !obj.Exported() {
				t.Errorf("policy marks %s as symRewrite, but ./%s does not export %s", name, relDir, name)
			}
		}
	}

	checkShim("inject/os", osSymbolPolicy)
	checkShim("inject/time", timeSymbolPolicy)
	checkShim("inject/sync", syncSymbolPolicy)
}
