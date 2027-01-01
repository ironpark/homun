package overlay

import (
	"fmt"
	"go/types"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

// TestClosedWorldStdlibClassification verifies both directions of the closed-world policy:
//  1. Every exported symbol in Go's stdlib os, path/filepath, time, sync, math/rand,
//     math/rand/v2, and net packages is classified in the policy table.
//  2. Every symRewrite entry in the policy table exists in the corresponding
//     github.com/ironpark/homun/inject/* shim with matching object kind and normalized
//     signature/type, and no stale/non-existent stdlib symbol keys linger in the tables.
//  3. Exported method sets (both value and pointer, checking both missing and unexpected
//     extra exported methods), normalized method signatures, and exported struct
//     fields/embeddedness (both directions) of rewritten concrete types match stdlib.
func TestClosedWorldStdlibClassification(t *testing.T) {
	// Load stdlib packages via go/packages rather than importer.Default() so this test
	// remains portable under GOFLAGS=-trimpath (where runtime.GOROOT() is empty).
	stdList := []string{"os", "path/filepath", "time", "sync", "math/rand", "math/rand/v2", "net"}
	loadedStd, err := packages.Load(&packages.Config{
		Mode: packages.NeedName | packages.NeedTypes,
	}, stdList...)
	if err != nil {
		t.Fatalf("load stdlib packages: %v", err)
	}
	stdPkgs := make(map[string]*types.Package, len(loadedStd))
	for _, p := range loadedStd {
		if len(p.Errors) > 0 {
			t.Fatalf("stdlib package %s errors: %v", p.PkgPath, p.Errors)
		}
		stdPkgs[p.PkgPath] = p.Types
	}
	importStd := func(pkgPath string) *types.Package {
		t.Helper()
		pkg, ok := stdPkgs[pkgPath]
		if !ok || pkg == nil {
			t.Fatalf("stdlib package %q not loaded", pkgPath)
		}
		return pkg
	}

	checkStdlib := func(pkgPath string, table map[string]symbolAction) {
		t.Helper()
		pkg := importStd(pkgPath)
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

	// Normalize rewritten shim package paths back to their stdlib paths and resolve type
	// aliases (e.g. os.FileMode == io/fs.FileMode) so types loaded via importer.Default()
	// and packages.Load compare cleanly by structural identity.
	// schedImportPath maps to "sync" because inject/sync aliases Mutex/RWMutex/WaitGroup/Once
	// directly to sched.* types.
	shimToStd := map[string]string{
		injectOSImportPath:       "os",
		injectFilepathImportPath: "path/filepath",
		injectTimeImportPath:     "time",
		injectSyncImportPath:     "sync",
		injectRandV1ImportPath:   "math/rand",
		injectRandV2ImportPath:   "math/rand/v2",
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
			var base string
			if obj := u.Obj(); obj != nil {
				if pkg := obj.Pkg(); pkg != nil {
					base = qual(pkg) + "." + obj.Name()
				} else {
					base = obj.Name()
				}
			} else {
				base = types.TypeString(u, qual)
			}
			if ta := u.TypeArgs(); ta != nil && ta.Len() > 0 {
				args := make([]string, ta.Len())
				for i := range ta.Len() {
					args[i] = canonicalType(ta.At(i))
				}
				return base + "[" + strings.Join(args, ", ") + "]"
			}
			return base
		case *types.TypeParam:
			return fmt.Sprintf("typeParam#%d", u.Index())
		case *types.Pointer:
			return "*" + canonicalType(u.Elem())
		case *types.Slice:
			return "[]" + canonicalType(u.Elem())
		case *types.Array:
			return fmt.Sprintf("[%d]%s", u.Len(), canonicalType(u.Elem()))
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
		case *types.Struct:
			parts := make([]string, u.NumFields())
			for i := range u.NumFields() {
				f := u.Field(i)
				var part string
				if f.Embedded() {
					part = canonicalType(f.Type())
				} else {
					part = f.Name() + " " + canonicalType(f.Type())
				}
				if tag := u.Tag(i); tag != "" {
					part += " " + strconv.Quote(tag)
				}
				parts[i] = part
			}
			return "struct{" + strings.Join(parts, "; ") + "}"
		case *types.Interface:
			parts := make([]string, 0, u.NumMethods()+u.NumEmbeddeds())
			for i := range u.NumMethods() {
				m := u.Method(i)
				parts = append(parts, m.Name()+canonicalType(m.Type())[len("func"):])
			}
			for i := range u.NumEmbeddeds() {
				parts = append(parts, canonicalType(u.EmbeddedType(i)))
			}
			slices.Sort(parts)
			return "interface{" + strings.Join(parts, "; ") + "}"
		case *types.Union:
			terms := make([]string, u.Len())
			for i := range u.Len() {
				term := u.Term(i)
				prefix := ""
				if term.Tilde() {
					prefix = "~"
				}
				terms[i] = prefix + canonicalType(term.Type())
			}
			slices.Sort(terms)
			return strings.Join(terms, "|")
		case *types.Signature:
			var b strings.Builder
			b.WriteString("func")
			if tps := u.TypeParams(); tps != nil && tps.Len() > 0 {
				b.WriteByte('[')
				for i := range tps.Len() {
					if i > 0 {
						b.WriteString(", ")
					}
					tp := tps.At(i)
					fmt.Fprintf(&b, "typeParam#%d %s", tp.Index(), canonicalType(tp.Constraint()))
				}
				b.WriteByte(']')
			}
			b.WriteByte('(')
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
	objKind := func(obj types.Object) string {
		switch obj.(type) {
		case *types.Func:
			return "func"
		case *types.TypeName:
			return "type"
		case *types.Var:
			return "var"
		case *types.Const:
			return "const"
		default:
			return fmt.Sprintf("%T", obj)
		}
	}
	checkShim := func(stdPkgPath, relDir string, table map[string]symbolAction) *types.Package {
		t.Helper()
		stdPkg := importStd(stdPkgPath)
		pkg := loadShim(relDir)
		stdScope := stdPkg.Scope()
		scope := pkg.Scope()
		for name, action := range table {
			if action != symRewrite {
				continue
			}
			shimObj := scope.Lookup(name)
			if shimObj == nil || !shimObj.Exported() {
				t.Errorf("policy marks %s.%s as symRewrite, but ./%s does not export %s", stdPkgPath, name, relDir, name)
				continue
			}
			stdObj := stdScope.Lookup(name)
			if stdObj == nil {
				continue
			}
			if gotKind, wantKind := objKind(shimObj), objKind(stdObj); gotKind != wantKind {
				t.Errorf("%s.%s object kind mismatch: want %s, got %s", stdPkgPath, name, wantKind, gotKind)
				continue
			}
			switch sObj := stdObj.(type) {
			case *types.Func:
				if wantSig, gotSig := canonicalType(sObj.Type()), canonicalType(shimObj.Type()); wantSig != gotSig {
					t.Errorf("%s.%s func signature mismatch:\n  want: %s\n  got:  %s", stdPkgPath, name, wantSig, gotSig)
				}
			case *types.Var:
				if wantType, gotType := canonicalType(sObj.Type()), canonicalType(shimObj.Type()); wantType != gotType {
					t.Errorf("%s.%s var type mismatch: want %s, got %s", stdPkgPath, name, wantType, gotType)
				}
			case *types.Const:
				cShim := shimObj.(*types.Const)
				if wantType, gotType := canonicalType(sObj.Type()), canonicalType(cShim.Type()); wantType != gotType {
					t.Errorf("%s.%s const type mismatch: want %s, got %s", stdPkgPath, name, wantType, gotType)
				}
				if wantVal, gotVal := sObj.Val().ExactString(), cShim.Val().ExactString(); wantVal != gotVal {
					t.Errorf("%s.%s const value mismatch: want %s, got %s", stdPkgPath, name, wantVal, gotVal)
				}
			}
		}
		return pkg
	}

	osShim := checkShim("os", "inject/os", osSymbolPolicy)
	checkShim("path/filepath", "inject/path/filepath", filepathSymbolPolicy)
	timeShim := checkShim("time", "inject/time", timeSymbolPolicy)
	syncShim := checkShim("sync", "inject/sync", syncSymbolPolicy)
	checkShim("math/rand", "inject/math/rand", randV1SymbolPolicy)
	checkShim("math/rand/v2", "inject/math/rand/v2", randV2SymbolPolicy)
	netShim := checkShim("net", "inject/net", netSymbolPolicy)

	checkMethodSet := func(label string, stdSet, shimSet *types.MethodSet, omitted map[string]bool) {
		t.Helper()
		stdMethods := make(map[string]*types.Signature, stdSet.Len())
		for i := range stdSet.Len() {
			sel := stdSet.At(i)
			if sel.Obj().Exported() {
				stdMethods[sel.Obj().Name()] = sel.Type().(*types.Signature)
			}
		}
		shimMethods := make(map[string]*types.Signature, shimSet.Len())
		for i := range shimSet.Len() {
			sel := shimSet.At(i)
			if sel.Obj().Exported() {
				shimMethods[sel.Obj().Name()] = sel.Type().(*types.Signature)
			}
		}
		for name, stdSig := range stdMethods {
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
			wantStr := canonicalType(stdSig)
			gotStr := canonicalType(gotSig)
			if wantStr != gotStr {
				t.Errorf("%s method %s signature mismatch:\n  want: %s\n  got:  %s", label, name, wantStr, gotStr)
			}
		}
		for name := range shimMethods {
			if _, exists := stdMethods[name]; !exists {
				t.Errorf("%s shim exports unexpected extra method %s not in stdlib", label, name)
			}
		}
	}

	checkTypeParity := func(stdPkgPath string, shimPkg *types.Package, typeName string, omitted map[string]bool) {
		t.Helper()
		stdPkg := importStd(stdPkgPath)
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
			stdFields := make(map[string]*types.Var, stdStruct.NumFields())
			for f := range stdStruct.Fields() {
				if f.Exported() {
					stdFields[f.Name()] = f
				}
			}
			shimFields := make(map[string]*types.Var, shimStruct.NumFields())
			for f := range shimStruct.Fields() {
				if f.Exported() {
					shimFields[f.Name()] = f
				}
			}
			for name, f := range stdFields {
				sf, ok := shimFields[name]
				if !ok {
					t.Errorf("%s.%s exported field %s missing from shim", stdPkgPath, typeName, name)
					continue
				}
				if sf.Embedded() != f.Embedded() {
					t.Errorf("%s.%s field %s embedded=%v, want %v", stdPkgPath, typeName, name, sf.Embedded(), f.Embedded())
				}
				if wantStr, gotStr := canonicalType(f.Type()), canonicalType(sf.Type()); wantStr != gotStr {
					t.Errorf("%s.%s field %s type mismatch: want %s, got %s", stdPkgPath, typeName, name, wantStr, gotStr)
				}
			}
			for name := range shimFields {
				if _, ok := stdFields[name]; !ok {
					t.Errorf("%s.%s shim exports unexpected extra field %s not in stdlib", stdPkgPath, typeName, name)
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
	checkTypeParity("sync", syncShim, "Mutex", nil)
	checkTypeParity("sync", syncShim, "RWMutex", nil)
	checkTypeParity("sync", syncShim, "WaitGroup", nil)
	checkTypeParity("sync", syncShim, "Once", nil)
	checkTypeParity("sync", syncShim, "Cond", nil)
	checkTypeParity("sync", syncShim, "Map", nil)
	checkTypeParity("sync", syncShim, "Pool", nil)
	checkTypeParity("net", netShim, "Dialer", nil)
	checkTypeParity("net", netShim, "ListenConfig", nil)
}
