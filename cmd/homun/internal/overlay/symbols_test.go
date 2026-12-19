package overlay

import (
	"go/importer"
	"go/types"
	"path/filepath"
	"testing"

	"golang.org/x/tools/go/packages"
)

// TestClosedWorldStdlibClassification verifies both directions of the closed-world policy:
//  1. Every exported symbol in Go's stdlib os, path/filepath, time, sync, math/rand,
//     math/rand/v2, and net packages is classified in the policy table.
//  2. Every symRewrite entry in the policy table actually exists in the corresponding
//     github.com/ironpark/homun/inject/* shim, and no stale/non-existent stdlib symbol keys
//     linger in the tables.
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
	checkStdlib("path/filepath", filepathSymbolPolicy)
	checkStdlib("time", timeSymbolPolicy)
	checkStdlib("sync", syncSymbolPolicy)
	checkStdlib("math/rand", randV1SymbolPolicy)
	checkStdlib("math/rand/v2", randV2SymbolPolicy)
	checkStdlib("net", netSymbolPolicy)

	// Verify reverse direction against local root module inject/* shims.
	rootDir, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	loadShim := func(relDir string) *types.Package {
		t.Helper()
		pkgs, err := packages.Load(&packages.Config{
			Mode: packages.NeedTypes | packages.NeedName,
			Dir:  rootDir,
		}, "./"+relDir)
		if err != nil || len(pkgs) != 1 || len(pkgs[0].Errors) > 0 {
			t.Fatalf("load shim ./%s: err=%v pkgs=%v", relDir, err, pkgs)
		}
		return pkgs[0].Types
	}
	checkShim := func(relDir string, table map[string]symbolAction) *types.Package {
		t.Helper()
		pkg := loadShim(relDir)
		scope := pkg.Scope()
		for name, action := range table {
			if action != symRewrite {
				continue
			}
			if obj := scope.Lookup(name); obj == nil || !obj.Exported() {
				t.Errorf("policy marks %s as symRewrite, but ./%s does not export %s", name, relDir, name)
			}
		}
		return pkg
	}

	osShim := checkShim("inject/os", osSymbolPolicy)
	checkShim("inject/path/filepath", filepathSymbolPolicy)
	timeShim := checkShim("inject/time", timeSymbolPolicy)
	syncShim := checkShim("inject/sync", syncSymbolPolicy)
	checkShim("inject/math/rand", randV1SymbolPolicy)
	checkShim("inject/math/rand/v2", randV2SymbolPolicy)
	checkShim("inject/net", netSymbolPolicy)

	// Check exported method-set and field parity for rewritten concrete types.
	checkTypeParity := func(stdPkgPath string, shimPkg *types.Package, typeName string, omitted map[string]bool) {
		t.Helper()
		stdPkg, err := imp.Import(stdPkgPath)
		if err != nil {
			t.Fatalf("import %q: %v", stdPkgPath, err)
		}
		stdObj := stdPkg.Scope().Lookup(typeName)
		shimObj := shimPkg.Scope().Lookup(typeName)
		if stdObj == nil || shimObj == nil {
			t.Fatalf("missing type %s in stdlib (%v) or shim (%v)", typeName, stdObj != nil, shimObj != nil)
		}
		stdPtr := types.NewMethodSet(types.NewPointer(stdObj.Type()))
		shimPtr := types.NewMethodSet(types.NewPointer(shimObj.Type()))
		shimMethods := make(map[string]bool, shimPtr.Len())
		for i := range shimPtr.Len() {
			shimMethods[shimPtr.At(i).Obj().Name()] = true
		}
		for i := range stdPtr.Len() {
			sel := stdPtr.At(i)
			name := sel.Obj().Name()
			if !sel.Obj().Exported() {
				continue
			}
			if omitted[name] {
				if shimMethods[name] {
					t.Errorf("%s.%s method %s is in omitted allowlist but implemented in shim", stdPkgPath, typeName, name)
				}
				continue
			}
			if !shimMethods[name] {
				t.Errorf("%s.%s method %s is exported in stdlib but missing from shim", stdPkgPath, typeName, name)
			}
		}
		if stdStruct, ok := stdObj.Type().Underlying().(*types.Struct); ok {
			shimStruct, ok := shimObj.Type().Underlying().(*types.Struct)
			if !ok {
				t.Fatalf("%s.%s shim underlying type is not struct", stdPkgPath, typeName)
			}
			shimFields := make(map[string]bool, shimStruct.NumFields())
			for f := range shimStruct.Fields() {
				if f.Exported() {
					shimFields[f.Name()] = true
				}
			}
			for f := range stdStruct.Fields() {
				if f.Exported() && !shimFields[f.Name()] {
					t.Errorf("%s.%s exported field %s missing from shim", stdPkgPath, typeName, f.Name())
				}
			}
		}
	}

	checkTypeParity("os", osShim, "File", map[string]bool{
		"Chdir":            true,
		"Chown":            true,
		"Fd":               true,
		"ReadFrom":         true,
		"Readdir":          true,
		"SetDeadline":      true,
		"SetReadDeadline":  true,
		"SetWriteDeadline": true,
		"SyscallConn":      true,
		"WriteTo":          true,
	})
	checkTypeParity("os", osShim, "Root", nil)
	checkTypeParity("time", timeShim, "Timer", nil)
	checkTypeParity("time", timeShim, "Ticker", nil)
	checkTypeParity("sync", syncShim, "Cond", nil)
	checkTypeParity("sync", syncShim, "Map", nil)
	checkTypeParity("sync", syncShim, "Pool", nil)
}
