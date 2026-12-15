package codegen

import (
	"bytes"
	"fmt"
	"go/types"
	"strings"
	"unicode"
)

type paramIR struct {
	name      string
	fieldName string
	typeExpr  string
	rawType   types.Type
	genExpr   string
	isError   bool
}

type methodIR struct {
	name    string
	hasCtx  bool
	params  []paramIR
	results []paramIR
}

func (g *generator) emitStateful(b *bytes.Buffer, ifaceName string) error {
	obj := g.srcPkg.Scope().Lookup(ifaceName)
	if obj == nil {
		return fmt.Errorf("homun gen: interface %q not found in package %s (note: types defined in *_test.go are not loaded)", ifaceName, g.srcPkg.Name())
	}
	tn, ok := obj.(*types.TypeName)
	if !ok {
		return fmt.Errorf("homun gen: %q is not a type", ifaceName)
	}
	if alias, ok := tn.Type().(*types.Alias); ok && alias.TypeParams().Len() > 0 {
		return fmt.Errorf("homun gen: generic interface alias %q is not supported in v1", ifaceName)
	}
	unaliased := types.Unalias(tn.Type())
	if named, ok := unaliased.(*types.Named); ok && named.TypeParams().Len() > 0 {
		return fmt.Errorf("homun gen: generic interface %q is not supported in v1", ifaceName)
	}
	iface, ok := unaliased.Underlying().(*types.Interface)
	if !ok {
		return fmt.Errorf("homun gen: %q is not an interface type", ifaceName)
	}
	if !iface.IsMethodSet() {
		return fmt.Errorf("homun gen: constraint-only interface %q is not supported in v1", ifaceName)
	}
	if iface.NumMethods() == 0 {
		return fmt.Errorf("homun gen: interface %q has no methods", ifaceName)
	}
	if !tn.Exported() && !g.samePkg {
		return fmt.Errorf("homun gen: interface %q is unexported and cannot be generated into package %s", ifaceName, g.outPkg)
	}

	if err := g.declareTopLevel(ifaceName + "Model"); err != nil {
		return err
	}
	if err := g.declareTopLevel(ifaceName + "SuiteBuilder"); err != nil {
		return err
	}
	if err := g.declareTopLevel("New" + ifaceName + "Suite"); err != nil {
		return err
	}

	// Avoid shadowing when the interface itself is named "M".
	modelTP := "M"
	if ifaceName == "M" {
		modelTP = "Model"
	}

	ifaceExpr := g.typeString(tn.Type())
	statefulAlias := g.imports.add("github.com/ironpark/homun/stateful", "stateful")

	methods := make([]methodIR, 0, iface.NumMethods())
	needsFmt := false
	for i := range iface.NumMethods() {
		fn := iface.Method(i)
		if !fn.Exported() && !g.samePkg {
			return fmt.Errorf("homun gen: %s.%s is unexported and cannot be invoked from package %s", ifaceName, fn.Name(), g.outPkg)
		}
		sig := fn.Type().(*types.Signature)
		if sig.Variadic() {
			return fmt.Errorf("homun gen: %s.%s: variadic methods are not supported in v1", ifaceName, fn.Name())
		}

		mir := methodIR{name: fn.Name()}
		pTuple := sig.Params()
		startIdx := 0
		if pTuple.Len() > 0 && isContextType(pTuple.At(0).Type()) {
			mir.hasCtx = true
			startIdx = 1
			g.imports.add("context", "context")
		}

		usedFieldNames := make(map[string]bool)
		for p := startIdx; p < pTuple.Len(); p++ {
			v := pTuple.At(p)
			if err := g.checkVisibleFromOutPkg(v.Type(), map[types.Type]bool{}); err != nil {
				return fmt.Errorf("homun gen: %s.%s param %d: %w", ifaceName, fn.Name(), p, err)
			}
			if err := validateStatefulParamType(v.Type(), map[types.Type]bool{}); err != nil {
				return fmt.Errorf("homun gen: %s.%s param %d: %w", ifaceName, fn.Name(), p, err)
			}
			if g.isMutableType(v.Type(), map[types.Type]bool{}) {
				if err := g.validateCloneableType(v.Type(), map[types.Type]bool{}); err != nil {
					return fmt.Errorf("homun gen: %s.%s param %d: %w", ifaceName, fn.Name(), p, err)
				}
			}
			pname := v.Name()
			if pname == "" || pname == "_" {
				pname = fmt.Sprintf("arg%d", p-startIdx)
			}
			fname := uniqueIdent(exportIdent(pname), usedFieldNames)

			genExpr, err := g.genExprForType(v.Type(), FieldTag{}, map[types.Type]bool{}, false)
			if err != nil {
				return fmt.Errorf("homun gen: %s.%s param %s: %w", ifaceName, fn.Name(), pname, err)
			}
			mir.params = append(mir.params, paramIR{
				name:      pname,
				fieldName: fname,
				typeExpr:  g.typeString(v.Type()),
				rawType:   v.Type(),
				genExpr:   genExpr,
			})
		}

		usedResultNames := map[string]bool{"m": true, "args": true, "a": true, "sut": true, "desc": true}
		rTuple := sig.Results()
		for r := range rTuple.Len() {
			v := rTuple.At(r)
			if err := g.checkVisibleFromOutPkg(v.Type(), map[types.Type]bool{}); err != nil {
				return fmt.Errorf("homun gen: %s.%s result %d: %w", ifaceName, fn.Name(), r, err)
			}
			isErr := isErrorType(v.Type())
			if !isErr {
				if _, isIface := types.Unalias(v.Type()).Underlying().(*types.Interface); isIface {
					return fmt.Errorf("homun gen: %s.%s result %d (%s): interface/handle return types are not supported in v1",
						ifaceName, fn.Name(), r, v.Type())
				}
				if err := g.validateCloneableType(v.Type(), map[types.Type]bool{}); err != nil {
					return fmt.Errorf("homun gen: %s.%s result %d: %w", ifaceName, fn.Name(), r, err)
				}
			}
			rname := v.Name()
			if rname == "" || rname == "_" {
				if isErr {
					rname = "err"
				} else {
					rname = fmt.Sprintf("res%d", r)
				}
			}
			gotName := uniqueIdent("got"+exportIdent(rname), usedResultNames)
			mir.results = append(mir.results, paramIR{
				name:      gotName,
				fieldName: exportIdent(rname),
				typeExpr:  g.typeString(v.Type()),
				rawType:   v.Type(),
				isError:   isErr,
			})
		}
		if len(mir.params) > 0 || len(mir.results) > 0 {
			needsFmt = true
		}
		methods = append(methods, mir)
	}

	var fmtAlias string
	if needsFmt {
		fmtAlias = g.imports.add("fmt", "fmt")
	}

	// 1. Emit per-method Args structs.
	for _, m := range methods {
		argsType := ifaceName + m.name + "Args"
		if err := g.declareTopLevel(argsType); err != nil {
			return err
		}
		if err := g.declareTopLevel(ifaceName + m.name + "Action"); err != nil {
			return err
		}
		fmt.Fprintf(b, "// %s holds generated arguments for %s.%s.\n", argsType, ifaceName, m.name)
		fmt.Fprintf(b, "type %s struct {\n", argsType)
		for _, p := range m.params {
			fmt.Fprintf(b, "\t%s %s\n", p.fieldName, p.typeExpr)
		}
		fmt.Fprintf(b, "}\n\n")
	}

	// 2. Emit <Iface>Model[M any] specification interface.
	modelIface := ifaceName + "Model"
	fmt.Fprintf(b, "// %s defines the reference model specification for %s.\n", modelIface, ifaceName)
	fmt.Fprintf(b, "type %s[%s any] interface {\n", modelIface, modelTP)
	fmt.Fprintf(b, "\tInitSUT() %s\n", ifaceExpr)
	fmt.Fprintf(b, "\tInitModel() %s\n", modelTP)
	for _, m := range methods {
		argsType := ifaceName + m.name + "Args"
		var sigParams []string
		sigParams = append(sigParams, "m *"+modelTP)
		if len(m.params) > 0 {
			sigParams = append(sigParams, "args "+argsType)
		}
		for _, r := range m.results {
			sigParams = append(sigParams, fmt.Sprintf("%s %s", r.name, r.typeExpr))
		}
		fmt.Fprintf(b, "\tModel%s(%s) error\n", m.name, strings.Join(sigParams, ", "))
	}
	fmt.Fprintf(b, "}\n\n")

	// 3. Emit per-method Action & immutable Observation types.
	for _, m := range methods {
		argsType := ifaceName + m.name + "Args"
		actType := ifaceName + m.name + "Action"

		fmt.Fprintf(b, "type %s[%s any] struct {\n", actType, modelTP)
		fmt.Fprintf(b, "\tspec %s[%s]\n", modelIface, modelTP)
		fmt.Fprintf(b, "\tpre  func(%s, %s) bool\n", modelTP, argsType)
		fmt.Fprintf(b, "\targs %s\n", argsType)
		fmt.Fprintf(b, "}\n\n")

		if len(m.params) == 0 {
			fmt.Fprintf(b, "func (a %s[%s]) String() string { return %q }\n\n", actType, modelTP, m.name+"()")
		} else {
			var placeholders, vals []string
			for _, p := range m.params {
				placeholders = append(placeholders, "%#v")
				vals = append(vals, "a.args."+p.fieldName)
			}
			fmt.Fprintf(b, "func (a %s[%s]) String() string {\n\treturn %s.Sprintf(%q, %s)\n}\n\n",
				actType, modelTP, fmtAlias, m.name+"("+strings.Join(placeholders, ", ")+")", strings.Join(vals, ", "))
		}

		fmt.Fprintf(b, "func (a %s[%s]) Pre(m %s) bool {\n", actType, modelTP, modelTP)
		fmt.Fprintf(b, "\tif a.pre != nil {\n\t\treturn a.pre(m, a.args)\n\t}\n\treturn true\n}\n\n")

		fmt.Fprintf(b, "func (a %s[%s]) Invoke(sut %s) %s.Observation[%s] {\n", actType, modelTP, ifaceExpr, statefulAlias, modelTP)
		var callArgs []string
		if m.hasCtx {
			ctxAlias := g.imports.add("context", "context")
			callArgs = append(callArgs, ctxAlias+".Background()")
		}
		for _, p := range m.params {
			argExpr := "a.args." + p.fieldName
			// Deep-clone mutable inputs (slices, maps, pointers, structs with mutable fields)
			// before passing to SUT so SUT mutations cannot corrupt a.args observed by
			// Model<Method> or reused across ParallelRetries.
			if g.isMutableType(p.rawType, map[types.Type]bool{}) {
				argExpr = g.deepCloneExpr(argExpr, p.rawType, 0)
			}
			callArgs = append(callArgs, argExpr)
		}
		if len(m.results) == 0 {
			fmt.Fprintf(b, "\tsut.%s(%s)\n", m.name, strings.Join(callArgs, ", "))
			fmt.Fprintf(b, "\tdesc := \"ok\"\n")
		} else {
			var lhs []string
			for _, r := range m.results {
				lhs = append(lhs, r.name)
			}
			fmt.Fprintf(b, "\t%s := sut.%s(%s)\n", strings.Join(lhs, ", "), m.name, strings.Join(callArgs, ", "))
			for _, r := range m.results {
				if g.isMutableType(r.rawType, map[types.Type]bool{}) {
					fmt.Fprintf(b, "\t%s = %s\n", r.name, g.deepCloneExpr(r.name, r.rawType, 0))
				}
			}
			var rPlaceholders, rVals []string
			for _, r := range m.results {
				rPlaceholders = append(rPlaceholders, "%v")
				rVals = append(rVals, r.name)
			}
			fmt.Fprintf(b, "\tdesc := %s.Sprintf(%q, %s)\n", fmtAlias, "("+strings.Join(rPlaceholders, ", ")+")", strings.Join(rVals, ", "))
		}

		var modelCallArgs []string
		modelCallArgs = append(modelCallArgs, "m")
		if len(m.params) > 0 {
			modelCallArgs = append(modelCallArgs, "a.args")
		}
		for _, r := range m.results {
			modelCallArgs = append(modelCallArgs, r.name)
		}
		fmt.Fprintf(b, "\treturn %s.Observe(desc, func(m *%s) error {\n\t\treturn a.spec.Model%s(%s)\n\t})\n}\n\n",
			statefulAlias, modelTP, m.name, strings.Join(modelCallArgs, ", "))
	}

	// 4. Emit <Iface>SuiteBuilder[M any] with compile-time typo-safe With<Method>Args & Pre<Method> hooks.
	builderType := ifaceName + "SuiteBuilder"
	fmt.Fprintf(b, "// %s builds sequential and parallel stateful configs for %s.\n", builderType, ifaceName)
	fmt.Fprintf(b, "type %s[%s any] struct {\n", builderType, modelTP)
	fmt.Fprintf(b, "\tspec           %s[%s]\n", modelIface, modelTP)
	fmt.Fprintf(b, "\tmaxSteps       int\n")
	fmt.Fprintf(b, "\tcloseSUT       func(%s)\n", ifaceExpr)
	fmt.Fprintf(b, "\tcheckInvariant func(%s, %s) error\n", ifaceExpr, modelTP)
	for _, m := range methods {
		argsType := ifaceName + m.name + "Args"
		fmt.Fprintf(b, "\tgen%s    func(%s) %s.Gen[%s]\n", m.name, modelTP, g.homunAlias, argsType)
		fmt.Fprintf(b, "\tpre%s    func(%s, %s) bool\n", m.name, modelTP, argsType)
		fmt.Fprintf(b, "\tweight%s int\n", m.name)
	}
	fmt.Fprintf(b, "}\n\n")

	fmt.Fprintf(b, "// New%sSuite initializes a %s with default argument generators.\n", ifaceName, builderType)
	fmt.Fprintf(b, "func New%sSuite[%s any](spec %s[%s]) *%s[%s] {\n", ifaceName, modelTP, modelIface, modelTP, builderType, modelTP)
	fmt.Fprintf(b, "\treturn &%s[%s]{\n", builderType, modelTP)
	fmt.Fprintf(b, "\t\tspec:     spec,\n")
	fmt.Fprintf(b, "\t\tmaxSteps: 50,\n")
	for _, m := range methods {
		argsType := ifaceName + m.name + "Args"
		fmt.Fprintf(b, "\t\tweight%s: 1,\n", m.name)
		if len(m.params) == 0 {
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			fmt.Fprintf(b, "\t\tgen%s: func(%s) %s.Gen[%s] { return %s.Const(%s{}) },\n", m.name, modelTP, g.homunAlias, argsType, genAlias, argsType)
		} else {
			fmt.Fprintf(b, "\t\tgen%s: func(%s) %s.Gen[%s] {\n", m.name, modelTP, g.homunAlias, argsType)
			fmt.Fprintf(b, "\t\t\treturn %s.Custom(func(s *%s.Source) %s {\n", g.homunAlias, g.homunAlias, argsType)
			fmt.Fprintf(b, "\t\t\t\treturn %s{\n", argsType)
			for _, p := range m.params {
				fmt.Fprintf(b, "\t\t\t\t\t%s: s.Draw(%s),\n", p.fieldName, p.genExpr)
			}
			fmt.Fprintf(b, "\t\t\t\t}\n\t\t\t})\n\t\t},\n")
		}
	}
	fmt.Fprintf(b, "\t}\n}\n\n")

	fmt.Fprintf(b, "func (b *%s[%s]) MaxSteps(n int) *%s[%s] { b.maxSteps = n; return b }\n", builderType, modelTP, builderType, modelTP)
	fmt.Fprintf(b, "func (b *%s[%s]) CloseSUT(fn func(%s)) *%s[%s] { b.closeSUT = fn; return b }\n", builderType, modelTP, ifaceExpr, builderType, modelTP)
	fmt.Fprintf(b, "func (b *%s[%s]) CheckInvariant(fn func(%s, %s) error) *%s[%s] { b.checkInvariant = fn; return b }\n\n", builderType, modelTP, ifaceExpr, modelTP, builderType, modelTP)

	for _, m := range methods {
		argsType := ifaceName + m.name + "Args"
		fmt.Fprintf(b, "func (b *%s[%s]) With%sArgs(fn func(%s) %s.Gen[%s]) *%s[%s] { b.gen%s = fn; return b }\n",
			builderType, modelTP, m.name, modelTP, g.homunAlias, argsType, builderType, modelTP, m.name)
		fmt.Fprintf(b, "func (b *%s[%s]) Pre%s(fn func(%s, %s) bool) *%s[%s] { b.pre%s = fn; return b }\n",
			builderType, modelTP, m.name, modelTP, argsType, builderType, modelTP, m.name)
		fmt.Fprintf(b, "func (b *%s[%s]) Weight%s(w int) *%s[%s] { b.weight%s = w; return b }\n\n",
			builderType, modelTP, m.name, builderType, modelTP, m.name)
	}

	fmt.Fprintf(b, "// Config returns a sequential stateful.Config ready for stateful.Run or stateful.Property.\n")
	fmt.Fprintf(b, "func (b *%s[%s]) Config() %s.Config[%s, %s] {\n", builderType, modelTP, statefulAlias, ifaceExpr, modelTP)
	fmt.Fprintf(b, "\treturn %s.Config[%s, %s]{\n", statefulAlias, ifaceExpr, modelTP)
	fmt.Fprintf(b, "\t\tMaxSteps:       b.maxSteps,\n")
	fmt.Fprintf(b, "\t\tNewSUT:         b.spec.InitSUT,\n")
	fmt.Fprintf(b, "\t\tCloseSUT:       b.closeSUT,\n")
	fmt.Fprintf(b, "\t\tNewModel:       b.spec.InitModel,\n")
	fmt.Fprintf(b, "\t\tCheckInvariant: b.checkInvariant,\n")
	fmt.Fprintf(b, "\t\tActions: []%s.ActionSpec[%s, %s]{\n", statefulAlias, ifaceExpr, modelTP)
	for _, m := range methods {
		argsType := ifaceName + m.name + "Args"
		actType := ifaceName + m.name + "Action"
		fmt.Fprintf(b, "\t\t\t%s.Spec(%q, b.weight%s, func(m %s) %s.Gen[%s[%s]] {\n", statefulAlias, m.name, m.name, modelTP, g.homunAlias, actType, modelTP)
		fmt.Fprintf(b, "\t\t\t\treturn b.gen%s(m).Map(func(args %s) %s[%s] {\n", m.name, argsType, actType, modelTP)
		fmt.Fprintf(b, "\t\t\t\t\treturn %s[%s]{spec: b.spec, pre: b.pre%s, args: args}\n", actType, modelTP, m.name)
		fmt.Fprintf(b, "\t\t\t\t})\n\t\t\t}),\n")
	}
	fmt.Fprintf(b, "\t\t},\n\t}\n}\n\n")

	fmt.Fprintf(b, "// ParallelConfig wraps Config() into a stateful.ParallelConfig ready for stateful.RunParallel.\n")
	fmt.Fprintf(b, "func (b *%s[%s]) ParallelConfig(clone func(%s) %s) %s.ParallelConfig[%s, %s] {\n", builderType, modelTP, modelTP, modelTP, statefulAlias, ifaceExpr, modelTP)
	fmt.Fprintf(b, "\treturn %s.ParallelConfig[%s, %s]{\n", statefulAlias, ifaceExpr, modelTP)
	fmt.Fprintf(b, "\t\tConfig:     b.Config(),\n")
	fmt.Fprintf(b, "\t\tCloneModel: clone,\n")
	fmt.Fprintf(b, "\t}\n}\n\n")

	return nil
}

func isContextType(t types.Type) bool {
	named, ok := types.Unalias(t).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "context" && named.Obj().Name() == "Context"
}

func isErrorType(t types.Type) bool {
	return types.Identical(types.Unalias(t), types.Universe.Lookup("error").Type())
}

func validateStatefulParamType(t types.Type, visiting map[types.Type]bool) error {
	unaliased := types.Unalias(t)
	if visiting[unaliased] {
		return fmt.Errorf("recursive parameter type %s is not supported in v1", t)
	}
	visiting[unaliased] = true
	defer delete(visiting, unaliased)

	switch u := unaliased.Underlying().(type) {
	case *types.Signature:
		return fmt.Errorf("function parameters (%s) are not supported in v1", t)
	case *types.Chan:
		return fmt.Errorf("channel parameters (%s) are not supported in v1", t)
	case *types.Interface:
		return fmt.Errorf("interface parameters (%s) are not supported in v1", t)
	case *types.Pointer:
		return validateStatefulParamType(u.Elem(), visiting)
	case *types.Slice:
		return validateStatefulParamType(u.Elem(), visiting)
	case *types.Map:
		if err := validateStatefulParamType(u.Key(), visiting); err != nil {
			return err
		}
		return validateStatefulParamType(u.Elem(), visiting)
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
	named, ok := types.Unalias(t).(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return false
	}
	pkg := named.Obj().Pkg().Path()
	name := named.Obj().Name()
	return (pkg == "time" && (name == "Time" || name == "Duration")) ||
		(pkg == "uuid" && name == "UUID") ||
		(pkg == "net/netip" && name == "Addr")
}

func isNoCopyType(t types.Type) bool {
	u := types.Unalias(t)
	named, ok := u.(*types.Named)
	if !ok {
		return false
	}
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
	// Detect standard Go `noCopy` convention (type with Lock() and Unlock() methods).
	hasLock, hasUnlock := false, false
	mset := types.NewMethodSet(types.NewPointer(u))
	for i := range mset.Len() {
		name := mset.At(i).Obj().Name()
		if name == "Lock" {
			hasLock = true
		} else if name == "Unlock" {
			hasUnlock = true
		}
	}
	return hasLock && hasUnlock
}

// validateCloneableType ensures a stateful param or result can be deeply snapshotted
// without copying lock values, hitting recursive cycles, or leaving shared mutable references.
func (g *generator) validateCloneableType(t types.Type, visiting map[types.Type]bool) error {
	if t == nil || isWellKnownImmutable(t) {
		return nil
	}
	u := types.Unalias(t)
	if isNoCopyType(u) {
		return fmt.Errorf("type %s contains a non-copyable lock/sync value and cannot be safely snapshotted", g.typeString(t))
	}
	if visiting[u] {
		return fmt.Errorf("recursive type %s cannot be deeply snapshotted automatically", g.typeString(t))
	}
	visiting[u] = true
	defer delete(visiting, u)

	switch x := u.Underlying().(type) {
	case *types.Basic:
		return nil
	case *types.Pointer:
		return g.validateCloneableType(x.Elem(), visiting)
	case *types.Slice:
		return g.validateCloneableType(x.Elem(), visiting)
	case *types.Array:
		return g.validateCloneableType(x.Elem(), visiting)
	case *types.Map:
		if g.isMutableType(x.Key(), map[types.Type]bool{}) {
			return fmt.Errorf("map key type %s in %s is mutable and cannot be safely snapshotted", g.typeString(x.Key()), g.typeString(t))
		}
		return g.validateCloneableType(x.Elem(), visiting)
	case *types.Struct:
		for i := range x.NumFields() {
			f := x.Field(i)
			if f.Name() == "_" {
				continue
			}
			if isNoCopyType(f.Type()) {
				return fmt.Errorf("field %s.%s (%s) is a non-copyable lock/sync value", g.typeString(t), f.Name(), g.typeString(f.Type()))
			}
			accessible := f.Exported() || (g.samePkg && f.Pkg() != nil && f.Pkg().Path() == g.srcPkg.Path())
			if !accessible {
				if g.hasAnyMutableField(f.Type(), map[types.Type]bool{}) {
					return fmt.Errorf("type %s has unexported mutable field %s (%s) from another package and cannot be deeply snapshotted",
						g.typeString(t), f.Name(), g.typeString(f.Type()))
				}
				continue
			}
			if err := g.validateCloneableType(f.Type(), visiting); err != nil {
				return err
			}
		}
		return nil
	case *types.Interface, *types.Signature, *types.Chan:
		return fmt.Errorf("nested %s in %s cannot be deeply snapshotted", u.String(), g.typeString(t))
	default:
		return nil
	}
}

// hasAnyMutableField reports whether t contains any slice, map, pointer, chan, func, or interface
// regardless of package visibility (used to detect external structs like bytes.Buffer).
func (g *generator) hasAnyMutableField(t types.Type, seen map[types.Type]bool) bool {
	if t == nil || isWellKnownImmutable(t) {
		return false
	}
	u := types.Unalias(t)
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
		for i := range x.NumFields() {
			if g.hasAnyMutableField(x.Field(i).Type(), seen) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func (g *generator) isMutableType(t types.Type, seen map[types.Type]bool) bool {
	if t == nil || isWellKnownImmutable(t) {
		return false
	}
	u := types.Unalias(t)
	if seen[u] {
		return false
	}
	seen[u] = true
	switch x := u.Underlying().(type) {
	case *types.Slice, *types.Map, *types.Pointer:
		return true
	case *types.Array:
		return g.isMutableType(x.Elem(), seen)
	case *types.Struct:
		for i := range x.NumFields() {
			f := x.Field(i)
			if f.Name() == "_" {
				continue
			}
			if !f.Exported() && (!g.samePkg || f.Pkg() == nil || f.Pkg().Path() != g.srcPkg.Path()) {
				continue
			}
			if g.isMutableType(f.Type(), seen) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func (g *generator) deepCloneExpr(expr string, t types.Type, depth int) string {
	if depth > 8 || !g.isMutableType(t, map[types.Type]bool{}) {
		return expr
	}
	u := types.Unalias(t)
	typeExpr := g.typeString(t)

	switch x := u.Underlying().(type) {
	case *types.Slice:
		if !g.isMutableType(x.Elem(), map[types.Type]bool{}) {
			slAlias := g.imports.add("slices", "slices")
			return fmt.Sprintf("%s.Clone(%s)", slAlias, expr)
		}
		src := fmt.Sprintf("src%d", depth)
		dst := fmt.Sprintf("dst%d", depth)
		idx := fmt.Sprintf("i%d", depth)
		elemClone := g.deepCloneExpr(fmt.Sprintf("%s[%s]", src, idx), x.Elem(), depth+1)
		return fmt.Sprintf("func(%s %s) %s { if %s == nil { return nil }; %s := make(%s, len(%s)); for %s := range %s { %s[%s] = %s }; return %s }(%s)",
			src, typeExpr, typeExpr, src, dst, typeExpr, src, idx, src, dst, idx, elemClone, dst, expr)

	case *types.Map:
		if !g.isMutableType(x.Elem(), map[types.Type]bool{}) {
			mpAlias := g.imports.add("maps", "maps")
			return fmt.Sprintf("%s.Clone(%s)", mpAlias, expr)
		}
		src := fmt.Sprintf("src%d", depth)
		dst := fmt.Sprintf("dst%d", depth)
		k := fmt.Sprintf("k%d", depth)
		v := fmt.Sprintf("v%d", depth)
		valClone := g.deepCloneExpr(v, x.Elem(), depth+1)
		return fmt.Sprintf("func(%s %s) %s { if %s == nil { return nil }; %s := make(%s, len(%s)); for %s, %s := range %s { %s[%s] = %s }; return %s }(%s)",
			src, typeExpr, typeExpr, src, dst, typeExpr, src, k, v, src, dst, k, valClone, dst, expr)

	case *types.Pointer:
		src := fmt.Sprintf("src%d", depth)
		cp := fmt.Sprintf("cp%d", depth)
		elemClone := g.deepCloneExpr("*"+src, x.Elem(), depth+1)
		if _, isDefined := u.(*types.Named); isDefined {
			return fmt.Sprintf("func(%s %s) %s { if %s == nil { return nil }; %s := %s; return %s(&%s) }(%s)",
				src, typeExpr, typeExpr, src, cp, elemClone, typeExpr, cp, expr)
		}
		return fmt.Sprintf("func(%s %s) %s { if %s == nil { return nil }; %s := %s; return &%s }(%s)",
			src, typeExpr, typeExpr, src, cp, elemClone, cp, expr)

	case *types.Array:
		src := fmt.Sprintf("src%d", depth)
		idx := fmt.Sprintf("i%d", depth)
		elemClone := g.deepCloneExpr(fmt.Sprintf("%s[%s]", src, idx), x.Elem(), depth+1)
		return fmt.Sprintf("func(%s %s) %s { for %s := range %s { %s[%s] = %s }; return %s }(%s)",
			src, typeExpr, typeExpr, idx, src, src, idx, elemClone, src, expr)

	case *types.Struct:
		src := fmt.Sprintf("src%d", depth)
		var stmts []string
		for i := range x.NumFields() {
			f := x.Field(i)
			if f.Name() == "_" {
				continue
			}
			if !f.Exported() && (!g.samePkg || f.Pkg() == nil || f.Pkg().Path() != g.srcPkg.Path()) {
				continue
			}
			if g.isMutableType(f.Type(), map[types.Type]bool{}) {
				fieldRef := src + "." + f.Name()
				stmts = append(stmts, fmt.Sprintf("%s = %s", fieldRef, g.deepCloneExpr(fieldRef, f.Type(), depth+1)))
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
