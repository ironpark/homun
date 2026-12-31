package codegen

import (
	"bytes"
	"fmt"
	"go/types"
	"strings"
	"unicode"
)

func (g *generator) ensureMutableReflectHelper(firstIface string) string {
	if !g.needsMutableReflectHelper {
		g.needsMutableReflectHelper = true
		base := "homunIsMutableReflectType"
		if firstIface != "" {
			base += "_" + firstIface
		}
		g.mutableReflectHelperName = g.uniqueTopLevelHelper(base)
		g.imports.add("reflect", "reflect")
	}
	return g.mutableReflectHelperName
}

func (g *generator) emitMutableReflectHelper(b *bytes.Buffer) {
	refAlias := g.imports.add("reflect", "reflect")
	fmt.Fprintf(b, "func %s(rt %s.Type, seen map[%s.Type]bool) bool {\n", g.mutableReflectHelperName, refAlias, refAlias)
	fmt.Fprintf(b, "\tif rt == nil || seen[rt] {\n\t\treturn false\n\t}\n")
	fmt.Fprintf(b, "\tif (rt.PkgPath() == \"time\" && (rt.Name() == \"Time\" || rt.Name() == \"Location\")) || (rt.PkgPath() == \"net/url\" && rt.Name() == \"Userinfo\") || (rt.PkgPath() == \"net/netip\" && (rt.Name() == \"Addr\" || rt.Name() == \"Prefix\" || rt.Name() == \"AddrPort\")) {\n\t\treturn false\n\t}\n")
	fmt.Fprintf(b, "\tif rt.Kind() == %s.Pointer {\n\t\te := rt.Elem()\n\t\tif (e.PkgPath() == \"time\" && e.Name() == \"Location\") || (e.PkgPath() == \"net/url\" && e.Name() == \"Userinfo\") {\n\t\t\treturn false\n\t\t}\n\t}\n", refAlias)
	// Reject sync/sync/atomic and noCopy (Lock+Unlock) types so they are never treated as safely copyable.
	fmt.Fprintf(b, "\tif rt.Kind() == %s.Struct && (rt.PkgPath() == \"sync\" || rt.PkgPath() == \"sync/atomic\") {\n\t\treturn true\n\t}\n", refAlias)
	fmt.Fprintf(b, "\tif rt.Kind() == %s.Struct {\n", refAlias)
	fmt.Fprintf(b, "\t\tpt := %s.PointerTo(rt)\n", refAlias)
	fmt.Fprintf(b, "\t\thasLocker := func(t %s.Type) bool {\n", refAlias)
	fmt.Fprintf(b, "\t\t\tlm, ok1 := t.MethodByName(\"Lock\")\n")
	fmt.Fprintf(b, "\t\t\tum, ok2 := t.MethodByName(\"Unlock\")\n")
	fmt.Fprintf(b, "\t\t\treturn ok1 && ok2 && lm.Type.NumIn() == 1 && lm.Type.NumOut() == 0 && um.Type.NumIn() == 1 && um.Type.NumOut() == 0\n")
	fmt.Fprintf(b, "\t\t}\n")
	fmt.Fprintf(b, "\t\tif hasLocker(pt) && !hasLocker(rt) {\n\t\t\treturn true\n\t\t}\n\t}\n")
	fmt.Fprintf(b, "\tswitch rt.Kind() {\n")
	fmt.Fprintf(b, "\tcase %s.Slice, %s.Map, %s.Pointer, %s.Chan, %s.Func, %s.Interface, %s.UnsafePointer:\n\t\treturn true\n",
		refAlias, refAlias, refAlias, refAlias, refAlias, refAlias, refAlias)
	fmt.Fprintf(b, "\tcase %s.Array:\n\t\tseen[rt] = true\n\t\treturn %s(rt.Elem(), seen)\n", refAlias, g.mutableReflectHelperName)
	fmt.Fprintf(b, "\tcase %s.Struct:\n\t\tseen[rt] = true\n\t\tfor i := range rt.NumField() {\n\t\t\tif %s(rt.Field(i).Type, seen) {\n\t\t\t\treturn true\n\t\t\t}\n\t\t}\n\t\treturn false\n",
		refAlias, g.mutableReflectHelperName)
	fmt.Fprintf(b, "\tdefault:\n\t\treturn false\n\t}\n}\n\n")
}

func (g *generator) ensureUnsafeBundleReflectHelper(firstIface string) string {
	if !g.needsUnsafeBundleReflectHelper {
		g.needsUnsafeBundleReflectHelper = true
		base := "homunIsUnsafeBundleReflectType"
		if firstIface != "" {
			base += "_" + firstIface
		}
		g.unsafeBundleReflectHelperName = g.uniqueTopLevelHelper(base)
		g.imports.add("reflect", "reflect")
	}
	return g.unsafeBundleReflectHelperName
}

func (g *generator) emitUnsafeBundleReflectHelper(b *bytes.Buffer) {
	refAlias := g.imports.add("reflect", "reflect")
	fmt.Fprintf(b, "func %s(rt %s.Type, seen map[%s.Type]bool) bool {\n", g.unsafeBundleReflectHelperName, refAlias, refAlias)
	fmt.Fprintf(b, "\tif rt == nil || seen[rt] {\n\t\treturn false\n\t}\n")
	fmt.Fprintf(b, "\tswitch rt.Kind() {\n")
	fmt.Fprintf(b, "\tcase %s.Interface, %s.Float32, %s.Float64, %s.Complex64, %s.Complex128, %s.Slice, %s.Map, %s.Func, %s.Chan:\n\t\treturn true\n",
		refAlias, refAlias, refAlias, refAlias, refAlias, refAlias, refAlias, refAlias, refAlias)
	fmt.Fprintf(b, "\tcase %s.Array:\n\t\tseen[rt] = true\n\t\treturn %s(rt.Elem(), seen)\n", refAlias, g.unsafeBundleReflectHelperName)
	fmt.Fprintf(b, "\tcase %s.Struct:\n\t\tseen[rt] = true\n\t\tfor i := range rt.NumField() {\n\t\t\tif %s(rt.Field(i).Type, seen) {\n\t\t\t\treturn true\n\t\t\t}\n\t\t}\n\t\treturn false\n",
		refAlias, g.unsafeBundleReflectHelperName)
	fmt.Fprintf(b, "\tdefault:\n\t\treturn false\n\t}\n}\n\n")
}

func isContextType(t types.Type) bool {
	named, ok := types.Unalias(t).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "context" && named.Obj().Name() == "Context"
}

func isErrorType(t types.Type) bool {
	return types.Identical(types.Unalias(t), types.Universe.Lookup("error").Type())
}

const maxTypeInspectDepth = 32

func (g *generator) validateBundleHandleType(t types.Type, visiting map[string]bool, depth int) (bool, error) {
	if depth > maxTypeInspectDepth {
		return false, fmt.Errorf("type %s exceeds maximum nesting depth (%d)", g.formatTypeForError(t), maxTypeInspectDepth)
	}
	u := types.Unalias(t)
	if tp, ok := u.(*types.TypeParam); ok {
		if !types.Comparable(tp) {
			return true, fmt.Errorf("type parameter %s is not comparable", tp.Obj().Name())
		}
		return true, nil
	}
	// Key cycle detection on the instantiated type string rather than named.Origin() so
	// nested instantiations like Box[Box[float64]] still inspect their inner type arguments.
	visitKey := types.TypeString(u, nil)
	if visiting[visitKey] {
		return false, nil
	}
	visiting[visitKey] = true
	defer delete(visiting, visitKey)

	switch x := u.Underlying().(type) {
	case *types.Basic:
		if x.Info()&types.IsFloat != 0 {
			return false, fmt.Errorf("float type %s is not safe as a spec.Bundle handle (NaN violates reflexive equality)", g.formatTypeForError(t))
		}
		if x.Info()&types.IsComplex != 0 {
			return false, fmt.Errorf("complex type %s is not safe as a spec.Bundle handle (NaN violates reflexive equality)", g.formatTypeForError(t))
		}
		return false, nil
	case *types.Pointer:
		return false, nil
	case *types.Interface:
		return false, fmt.Errorf("interface type %s is not safe as a spec.Bundle handle (runtime == can panic on uncomparable dynamic values)", g.formatTypeForError(t))
	case *types.Slice:
		return false, fmt.Errorf("slice type %s is not comparable and cannot be used as a spec.Bundle handle", g.formatTypeForError(t))
	case *types.Map:
		return false, fmt.Errorf("map type %s is not comparable and cannot be used as a spec.Bundle handle", g.formatTypeForError(t))
	case *types.Signature:
		return false, fmt.Errorf("function type %s is not comparable and cannot be used as a spec.Bundle handle", g.formatTypeForError(t))
	case *types.Chan:
		return false, fmt.Errorf("channel type %s is not supported as a spec.Bundle handle", g.formatTypeForError(t))
	case *types.Array:
		return g.validateBundleHandleType(x.Elem(), visiting, depth+1)
	case *types.Struct:
		hasTP := false
		for f := range x.Fields() {
			fieldHasTP, err := g.validateBundleHandleType(f.Type(), visiting, depth+1)
			if err != nil {
				return false, fmt.Errorf("struct %s field %s: %w", g.formatTypeForError(t), f.Name(), err)
			}
			if fieldHasTP {
				hasTP = true
			}
		}
		return hasTP, nil
	default:
		if !types.Comparable(u) {
			return false, fmt.Errorf("type %s is not comparable and cannot be used as a spec.Bundle handle", g.formatTypeForError(t))
		}
		return false, nil
	}
}

func validateStatefulParamType(t types.Type, visiting map[string]bool, depth int) error {
	if depth > maxTypeInspectDepth {
		return fmt.Errorf("type %s exceeds maximum nesting depth (%d)", t, maxTypeInspectDepth)
	}
	unaliased := types.Unalias(t)
	if _, isTP := unaliased.(*types.TypeParam); isTP {
		return nil
	}
	visitKey := types.TypeString(unaliased, nil)
	if visiting[visitKey] {
		return fmt.Errorf("recursive parameter type %s is not supported", t)
	}
	visiting[visitKey] = true
	defer delete(visiting, visitKey)

	switch u := unaliased.Underlying().(type) {
	case *types.Signature:
		return fmt.Errorf("function parameters (%s) are not supported", t)
	case *types.Chan:
		return fmt.Errorf("channel parameters (%s) are not supported", t)
	case *types.Interface:
		return fmt.Errorf("interface parameters (%s) are not supported", t)
	case *types.Pointer:
		return validateStatefulParamType(u.Elem(), visiting, depth+1)
	case *types.Slice:
		return validateStatefulParamType(u.Elem(), visiting, depth+1)
	case *types.Array:
		return validateStatefulParamType(u.Elem(), visiting, depth+1)
	case *types.Map:
		if err := validateStatefulParamType(u.Key(), visiting, depth+1); err != nil {
			return err
		}
		return validateStatefulParamType(u.Elem(), visiting, depth+1)
	}
	return nil
}

func uniqueIdent(base string, used map[string]bool) string {
	name := base
	for i := 2; used[name]; i++ {
		name = fmt.Sprintf("%s%d", base, i)
	}
	used[name] = true
	return name
}

func exportIdent(s string) string {
	if s == "" {
		return "Arg"
	}
	runes := []rune(s)
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes)
}

func isWellKnownImmutable(t types.Type) bool {
	u := types.Unalias(t)
	if ptr, ok := u.Underlying().(*types.Pointer); ok {
		if elemNamed, ok := types.Unalias(ptr.Elem()).(*types.Named); ok && elemNamed.Obj().Pkg() != nil {
			pkg := elemNamed.Obj().Pkg().Path()
			name := elemNamed.Obj().Name()
			return (pkg == "time" && name == "Location") || (pkg == "net/url" && name == "Userinfo")
		}
		return false
	}
	named, ok := u.(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return false
	}
	pkg := named.Obj().Pkg().Path()
	name := named.Obj().Name()
	return (pkg == "time" && (name == "Time" || name == "Duration" || name == "Location")) ||
		(pkg == "net/url" && name == "Userinfo") ||
		(pkg == "uuid" && name == "UUID") ||
		(pkg == "net/netip" && (name == "Addr" || name == "Prefix" || name == "AddrPort"))
}

func isWellKnownCloneableBigPtr(t types.Type) (string, bool) {
	ptr, ok := types.Unalias(t).Underlying().(*types.Pointer)
	if !ok {
		return "", false
	}
	named, ok := types.Unalias(ptr.Elem()).(*types.Named)
	if !ok || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != "math/big" {
		return "", false
	}
	switch named.Obj().Name() {
	case "Int", "Rat":
		return named.Obj().Name(), true
	default:
		return "", false
	}
}

func isNoCopyType(t types.Type) bool {
	u := types.Unalias(t)
	named, ok := u.(*types.Named)
	if !ok {
		return false
	}
	if _, isStruct := u.Underlying().(*types.Struct); isStruct {
		if pkg := named.Obj().Pkg(); pkg != nil {
			p := pkg.Path()
			n := named.Obj().Name()
			if p == "sync" {
				switch n {
				case "Mutex", "RWMutex", "WaitGroup", "Once", "Cond", "Map", "Pool":
					return true
				}
			}
			if p == "sync/atomic" {
				return true
			}
		}
	}
	return hasPtrOnlyLockUnlock(u)
}

func isFuncType(t types.Type) bool {
	u := types.Unalias(t)
	if _, isTP := u.(*types.TypeParam); isTP {
		return false
	}
	_, ok := u.Underlying().(*types.Signature)
	return ok
}

const maxAutoCloneDepth = 8

// validateCloneableType ensures a stateful param or result can be deeply snapshotted
// without copying lock values, hitting recursive cycles, exceeding auto-clone depth, or leaving shared mutable references.
func (g *generator) validateCloneableType(t types.Type, visiting map[string]bool, depth int) error {
	if t == nil || isWellKnownImmutable(t) {
		return nil
	}
	if _, ok := isWellKnownCloneableBigPtr(t); ok {
		return nil
	}
	if depth > maxAutoCloneDepth && g.isMutableType(t, map[types.Type]bool{}) {
		return fmt.Errorf("type %s exceeds maximum automatic deep-clone nesting depth (%d)", g.formatTypeForError(t), maxAutoCloneDepth)
	}
	u := types.Unalias(t)
	if _, isTP := u.(*types.TypeParam); isTP {
		// Generic type parameters are guarded at Config()/Validate() time via reflect.TypeFor[P](),
		// and cloned via WithClone<P> when provided.
		return nil
	}
	if isNoCopyType(u) {
		return fmt.Errorf("type %s contains a non-copyable lock/sync value and cannot be safely snapshotted", g.formatTypeForError(t))
	}
	if g.noCopyLockCache == nil {
		g.noCopyLockCache = make(map[types.Type]noCopyLockResult)
		g.ptrOnlyLockCache = make(map[types.Type]bool)
	}
	if reason, bad := hasNoCopyLockMemo(u, map[string]bool{}, g.noCopyLockCache, g.ptrOnlyLockCache); bad {
		return fmt.Errorf("type %s contains a non-copyable lock/sync value (%s) and cannot be safely snapshotted", g.formatTypeForError(t), reason)
	}
	visitKey := types.TypeString(u, nil)
	if g.cloneableClean != nil {
		if bestDepth, ok := g.cloneableClean[visitKey]; ok && depth <= bestDepth {
			return nil
		}
	}
	if visiting[visitKey] {
		return fmt.Errorf("recursive type %s cannot be deeply snapshotted automatically", g.formatTypeForError(t))
	}
	visiting[visitKey] = true
	defer delete(visiting, visitKey)

	recordClean := func() {
		if g.cloneableClean == nil {
			g.cloneableClean = make(map[string]int)
		}
		if prev, ok := g.cloneableClean[visitKey]; !ok || depth > prev {
			g.cloneableClean[visitKey] = depth
		}
	}

	switch x := u.Underlying().(type) {
	case *types.Basic:
		recordClean()
		return nil
	case *types.Pointer:
		if err := g.validateCloneableType(x.Elem(), visiting, depth+1); err != nil {
			return err
		}
		recordClean()
		return nil
	case *types.Slice:
		if err := g.validateCloneableType(x.Elem(), visiting, depth+1); err != nil {
			return err
		}
		recordClean()
		return nil
	case *types.Array:
		if err := g.validateCloneableType(x.Elem(), visiting, depth+1); err != nil {
			return err
		}
		recordClean()
		return nil
	case *types.Map:
		if g.isConcreteMutableType(x.Key(), map[types.Type]bool{}) {
			return fmt.Errorf("map key type %s in %s is mutable and cannot be safely snapshotted", g.formatTypeForError(x.Key()), g.formatTypeForError(t))
		}
		if err := g.validateCloneableType(x.Elem(), visiting, depth+1); err != nil {
			return err
		}
		recordClean()
		return nil
	case *types.Struct:
		for f := range x.Fields() {
			if f.Name() == "_" {
				continue
			}
			if isNoCopyType(f.Type()) {
				return fmt.Errorf("field %s.%s (%s) is a non-copyable lock/sync value", g.formatTypeForError(t), f.Name(), g.formatTypeForError(f.Type()))
			}
			if reason, bad := hasNoCopyLockMemo(f.Type(), map[string]bool{}, g.noCopyLockCache, g.ptrOnlyLockCache); bad {
				return fmt.Errorf("field %s.%s (%s) contains a non-copyable lock/sync value (%s)", g.formatTypeForError(t), f.Name(), g.formatTypeForError(f.Type()), reason)
			}
			if !g.isFieldAccessible(f) {
				if g.hasAnyMutableField(f.Type(), map[types.Type]bool{}) {
					return fmt.Errorf("type %s has unexported mutable field %s (%s) from another package and cannot be deeply snapshotted",
						g.formatTypeForError(t), f.Name(), g.formatTypeForError(f.Type()))
				}
				continue
			}
			if err := g.validateCloneableType(f.Type(), visiting, depth+1); err != nil {
				return err
			}
		}
		recordClean()
		return nil
	case *types.Interface, *types.Signature, *types.Chan:
		return fmt.Errorf("nested %s in %s cannot be deeply snapshotted", u.String(), g.formatTypeForError(t))
	default:
		recordClean()
		return nil
	}
}

func (g *generator) isFieldAccessible(f *types.Var) bool {
	return f.Exported() || g.isInOutPkg(f.Pkg())
}

// isConcreteMutableType reports whether t is definitely mutable without counting generic type parameters.
func (g *generator) isConcreteMutableType(t types.Type, seen map[types.Type]bool) bool {
	return g.isMutableTypeInternal(t, seen, false)
}

// hasAnyMutableField reports whether t contains any slice, map, pointer, chan, func, or interface
// regardless of package visibility (used to detect external structs like bytes.Buffer).
func (g *generator) hasAnyMutableField(t types.Type, seen map[types.Type]bool) bool {
	if t == nil || isWellKnownImmutable(t) {
		return false
	}
	u := types.Unalias(t)
	if _, isTP := u.(*types.TypeParam); isTP {
		return true
	}
	if seen[u] {
		return true
	}
	seen[u] = true
	switch x := u.Underlying().(type) {
	case *types.Slice, *types.Map, *types.Pointer, *types.Chan, *types.Signature, *types.Interface:
		return true
	case *types.Array:
		return g.hasAnyMutableField(x.Elem(), seen)
	case *types.Struct:
		for field := range x.Fields() {
			if g.hasAnyMutableField(field.Type(), seen) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func (g *generator) isMutableType(t types.Type, seen map[types.Type]bool) bool {
	return g.isMutableTypeInternal(t, seen, true)
}

func (g *generator) isMutableTypeInternal(t types.Type, seen map[types.Type]bool, includeTypeParams bool) bool {
	if t == nil || isWellKnownImmutable(t) {
		return false
	}
	u := types.Unalias(t)
	if _, isTP := u.(*types.TypeParam); isTP {
		return includeTypeParams
	}
	var cache map[types.Type]bool
	if includeTypeParams {
		if g.mutableCache == nil {
			g.mutableCache = make(map[types.Type]bool)
		}
		cache = g.mutableCache
	} else {
		if g.mutableNoTPCache == nil {
			g.mutableNoTPCache = make(map[types.Type]bool)
		}
		cache = g.mutableNoTPCache
	}
	if v, ok := cache[u]; ok {
		return v
	}
	if seen[u] {
		return false
	}
	seen[u] = true
	var res bool
	switch x := u.Underlying().(type) {
	case *types.Slice, *types.Map, *types.Pointer:
		res = true
	case *types.Array:
		res = g.isMutableTypeInternal(x.Elem(), seen, includeTypeParams)
	case *types.Struct:
		for f := range x.Fields() {
			if f.Name() == "_" || !g.isFieldAccessible(f) {
				continue
			}
			if g.isMutableTypeInternal(f.Type(), seen, includeTypeParams) {
				res = true
				break
			}
		}
	}
	if res || len(seen) == 1 {
		cache[u] = res
	}
	return res
}

func (g *generator) deepCloneExpr(expr string, t types.Type, depth int, actRecv string, tpCloneFields map[string]string) string {
	if depth > maxAutoCloneDepth || !g.isMutableType(t, map[types.Type]bool{}) {
		return expr
	}
	u := types.Unalias(t)
	typeExpr := g.typeString(t)

	if tp, ok := u.(*types.TypeParam); ok {
		if cf, ok := tpCloneFields[tp.Obj().Name()]; ok {
			src := fmt.Sprintf("src%d", depth)
			return fmt.Sprintf("func(%s %s) %s { if %s.%s != nil { return %s.%s(%s) }; return %s }(%s)",
				src, typeExpr, typeExpr, actRecv, cf, actRecv, cf, src, src, expr)
		}
		return expr
	}

	switch x := u.Underlying().(type) {
	case *types.Slice:
		if !g.isMutableType(x.Elem(), map[types.Type]bool{}) {
			slAlias := g.imports.add("slices", "slices")
			return fmt.Sprintf("%s.Clone(%s)", slAlias, expr)
		}
		src := fmt.Sprintf("src%d", depth)
		dst := fmt.Sprintf("dst%d", depth)
		idx := fmt.Sprintf("i%d", depth)
		elemClone := g.deepCloneExpr(fmt.Sprintf("%s[%s]", src, idx), x.Elem(), depth+1, actRecv, tpCloneFields)
		return fmt.Sprintf("func(%s %s) %s { if %s == nil { return nil }; %s := make(%s, len(%s)); for %s := range %s { %s[%s] = %s }; return %s }(%s)",
			src, typeExpr, typeExpr, src, dst, typeExpr, src, idx, src, dst, idx, elemClone, dst, expr)

	case *types.Map:
		keyMut := g.isConcreteMutableType(x.Key(), map[types.Type]bool{})
		valMut := g.isMutableType(x.Elem(), map[types.Type]bool{})
		if !keyMut && !valMut {
			mpAlias := g.imports.add("maps", "maps")
			return fmt.Sprintf("%s.Clone(%s)", mpAlias, expr)
		}
		src := fmt.Sprintf("src%d", depth)
		dst := fmt.Sprintf("dst%d", depth)
		k := fmt.Sprintf("k%d", depth)
		v := fmt.Sprintf("v%d", depth)
		keyClone := k
		if keyMut {
			keyClone = g.deepCloneExpr(k, x.Key(), depth+1, actRecv, tpCloneFields)
		}
		valClone := v
		if valMut {
			valClone = g.deepCloneExpr(v, x.Elem(), depth+1, actRecv, tpCloneFields)
		}
		return fmt.Sprintf("func(%s %s) %s { if %s == nil { return nil }; %s := make(%s, len(%s)); for %s, %s := range %s { %s[%s] = %s }; return %s }(%s)",
			src, typeExpr, typeExpr, src, dst, typeExpr, src, k, v, src, dst, keyClone, valClone, dst, expr)

	case *types.Pointer:
		src := fmt.Sprintf("src%d", depth)
		if bigName, ok := isWellKnownCloneableBigPtr(t); ok {
			bigAlias := g.imports.add("math/big", "big")
			if _, isDefined := u.(*types.Named); isDefined {
				return fmt.Sprintf("func(%s %s) %s { if %s == nil { return nil }; return %s(new(%s.%s).Set((*%s.%s)(%s))) }(%s)",
					src, typeExpr, typeExpr, src, typeExpr, bigAlias, bigName, bigAlias, bigName, src, expr)
			}
			return fmt.Sprintf("func(%s %s) %s { if %s == nil { return nil }; return new(%s.%s).Set(%s) }(%s)",
				src, typeExpr, typeExpr, src, bigAlias, bigName, src, expr)
		}
		cp := fmt.Sprintf("cp%d", depth)
		elemClone := g.deepCloneExpr("*"+src, x.Elem(), depth+1, actRecv, tpCloneFields)
		if _, isDefined := u.(*types.Named); isDefined {
			return fmt.Sprintf("func(%s %s) %s { if %s == nil { return nil }; %s := %s; return %s(&%s) }(%s)",
				src, typeExpr, typeExpr, src, cp, elemClone, typeExpr, cp, expr)
		}
		return fmt.Sprintf("func(%s %s) %s { if %s == nil { return nil }; %s := %s; return &%s }(%s)",
			src, typeExpr, typeExpr, src, cp, elemClone, cp, expr)

	case *types.Array:
		src := fmt.Sprintf("src%d", depth)
		idx := fmt.Sprintf("i%d", depth)
		elemClone := g.deepCloneExpr(fmt.Sprintf("%s[%s]", src, idx), x.Elem(), depth+1, actRecv, tpCloneFields)
		return fmt.Sprintf("func(%s %s) %s { for %s := range %s { %s[%s] = %s }; return %s }(%s)",
			src, typeExpr, typeExpr, idx, src, src, idx, elemClone, src, expr)

	case *types.Struct:
		src := fmt.Sprintf("src%d", depth)
		var stmts []string
		for f := range x.Fields() {
			if f.Name() == "_" {
				continue
			}
			if !f.Exported() && !g.isInOutPkg(f.Pkg()) {
				continue
			}
			if g.isMutableType(f.Type(), map[types.Type]bool{}) {
				fieldRef := src + "." + f.Name()
				stmts = append(stmts, fmt.Sprintf("%s = %s", fieldRef, g.deepCloneExpr(fieldRef, f.Type(), depth+1, actRecv, tpCloneFields)))
			}
		}
		if len(stmts) == 0 {
			return expr
		}
		return fmt.Sprintf("func(%s %s) %s { %s; return %s }(%s)",
			src, typeExpr, typeExpr, strings.Join(stmts, "; "), src, expr)
	}
	return expr
}
