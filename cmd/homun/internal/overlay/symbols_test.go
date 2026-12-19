package overlay

import (
	"go/importer"
	"go/types"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

// TestClosedWorldStdlibClassification verifies both directions of the closed-world policy:
//  1. Every exported symbol in Go's stdlib os, path/filepath, time, sync, math/rand,
//     math/rand/v2, and net packages is classified in the policy table.
//  2. Every symRewrite entry in the policy table actually exists in the corresponding
//     github.com/ironpark/homun/inject/* shim, and no stale/non-existent stdlib symbol keys
//     linger in the tables.
//  3. Exported method sets (both value and pointer), normalized method signatures, and
//     exported struct fields/embeddedness of rewritten concrete types match stdlib.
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
	netShim := checkShim("inject/net", netSymbolPolicy)

	// Normalize rewritten shim package paths back to their stdlib paths and resolve type
	// aliases (e.g. os.FileMode == io/fs.FileMode) so types loaded via importer.Default()
	// and packages.Load compare cleanly by structural identity.
	shimToStd := map[string]string{
		injectOSImportPath:       "os",
		injectFilepathImportPath: "path/filepath",
		injectTimeImportPath:     "time",
		injectSyncImportPath:     "sync",
		injectNetImportPath:      "net",
		schedImportPath:          "sync",
	}
	qual := func(pkg *types.Package) string {
		if pkg == nil {
			return ""
		}
		p := pkg.Path()
		if std, ok := shimToStd[p]; ok {
			return std
		}
		return p
	}
	var canonicalType func(types.Type) string
	canonicalType = func(ty types.Type) string {
		if ty == nil {
			return "<nil>"
		}
		ty = types.Unalias(ty)
		switch u := ty.(type) {
		case *types.Named:
			return types.TypeString(u, qual)
		case *types.Pointer:
			return "*" + canonicalType(u.Elem())
		case *types.Slice:
			return "[]" + canonicalType(u.Elem())
		case *types.Array:
			return types.TypeString(types.NewArray(types.Typ[types.Bool], u.Len()), qual)[:len(types.TypeString(types.NewArray(types.Typ[types.Bool], u.Len()), qual))-4] + canonicalType(u.Elem())
		case *types.Chan:
			switch u.Dir() {
			case types.SendOnly:
				return "chan<- " + canonicalType(u.Elem())
			case types.RecvOnly:
				return "<-chan " + canonicalType(u.Elem())
			default:
				return "chan " + canonicalType(u.Elem())
			}
		case *types.Map:
			return "map[" + canonicalType(u.Key()) + "]" + canonicalType(u.Elem())
		case *types.Signature:
			var b strings.Builder
			b.WriteString("func(")
			for i := range u.Params().Len() {
				if i > 0 {
					b.WriteString(", ")
				}
				p := u.Params().At(i)
				if u.Variadic() && i == u.Params().Len()-1 {
					b.WriteString("...")
					b.WriteString(canonicalType(p.Type().(*types.Slice).Elem()))
				} else {
					b.WriteString(canonicalType(p.Type()))
				}
			}
			b.WriteByte(')')
			switch n := u.Results().Len(); n {
			case 0:
			case 1:
				b.WriteByte(' ')
				b.WriteString(canonicalType(u.Results().At(0).Type()))
			default:
				b.WriteString(" (")
				for i := range n {
					if i > 0 {
						b.WriteString(", ")
					}
					b.WriteString(canonicalType(u.Results().At(i).Type()))
				}
				b.WriteByte(')')
			}
			return b.String()
		default:
			return types.TypeString(u, qual)
		}
	}

	checkMethodSet := func(label string, stdSet, shimSet *types.MethodSet, omitted map[string]bool) {
		t.Helper()
		shimMethods := make(map[string]*types.Signature, shimSet.Len())
		for i := range shimSet.Len() {
			sel := shimSet.At(i)
			if sel.Obj().Exported() {
				shimMethods[sel.Obj().Name()] = sel.Type().(*types.Signature)
			}
		}
		for i := range stdSet.Len() {
			sel := stdSet.At(i)
			name := sel.Obj().Name()
			if !sel.Obj().Exported() {
				continue
			}
			if omitted[name] {
				if _, exists := shimMethods[name]; exists {
					t.Errorf("%s method %s is in omitted allowlist but implemented in shim", label, name)
				}
				continue
			}
			gotSig, exists := shimMethods[name]
			if !exists {
				t.Errorf("%s method %s is exported in stdlib but missing from shim", label, name)
				continue
			}
			wantStr := canonicalType(sel.Type())
			gotStr := canonicalType(gotSig)
			if wantStr != gotStr {
				t.Errorf("%s method %s signature mismatch:\n  want: %s\n  got:  %s", label, name, wantStr, gotStr)
			}
		}
	}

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
		checkMethodSet(stdPkgPath+"."+typeName, types.NewMethodSet(stdObj.Type()), types.NewMethodSet(shimObj.Type()), omitted)
		checkMethodSet("*"+stdPkgPath+"."+typeName, types.NewMethodSet(types.NewPointer(stdObj.Type())), types.NewMethodSet(types.NewPointer(shimObj.Type())), omitted)
		if stdStruct, ok := stdObj.Type().Underlying().(*types.Struct); ok {
			shimStruct, ok := shimObj.Type().Underlying().(*types.Struct)
			if !ok {
				t.Fatalf("%s.%s shim underlying type is not struct", stdPkgPath, typeName)
			}
			shimFields := make(map[string]*types.Var, shimStruct.NumFields())
			for f := range shimStruct.Fields() {
				if f.Exported() {
					shimFields[f.Name()] = f
				}
			}
			for f := range stdStruct.Fields() {
				if !f.Exported() {
					continue
				}
				sf, ok := shimFields[f.Name()]
				if !ok {
					t.Errorf("%s.%s exported field %s missing from shim", stdPkgPath, typeName, f.Name())
					continue
				}
				if sf.Embedded() != f.Embedded() {
					t.Errorf("%s.%s field %s embedded=%v, want %v", stdPkgPath, typeName, f.Name(), sf.Embedded(), f.Embedded())
				}
				if wantStr, gotStr := canonicalType(f.Type()), canonicalType(sf.Type()); wantStr != gotStr {
					t.Errorf("%s.%s field %s type mismatch: want %s, got %s", stdPkgPath, typeName, f.Name(), wantStr, gotStr)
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
	checkTypeParity("net", netShim, "Dialer", nil)
	checkTypeParity("net", netShim, "ListenConfig", nil)
}
