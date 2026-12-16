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
	cloneable bool
}

type methodIR struct {
	name       string
	hasCtx     bool
	customArgs bool
	params     []paramIR
	results    []paramIR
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
	unaliased := types.Unalias(tn.Type())
	iface, ok := unaliased.Underlying().(*types.Interface)
	if !ok {
		return fmt.Errorf("homun gen: %q is not an interface type", ifaceName)
	}
	if !iface.IsMethodSet() {
		return fmt.Errorf("homun gen: constraint-only interface %q is not supported", ifaceName)
	}
	if iface.NumMethods() == 0 {
		return fmt.Errorf("homun gen: interface %q has no methods", ifaceName)
	}
	if !tn.Exported() && !g.samePkg {
		return fmt.Errorf("homun gen: interface %q is unexported and cannot be generated into package %s", ifaceName, g.outPkg)
	}

	tps, err := g.extractTypeParamsFromType(tn.Type(), ifaceName)
	if err != nil {
		return err
	}
	tpDecl := formatTypeParamDecl(tps)
	tpArgs := formatTypeParamArgs(tps)

	tpSet := make(map[string]bool, len(tps))
	tpGenVars := make(map[string]string, len(tps))
	tpCloneFields := make(map[string]string, len(tps))
	tpNoCloneFields := make(map[string]string, len(tps))
	tpWithCloneMethods := make(map[string]string, len(tps))
	tpNoCloneMethods := make(map[string]string, len(tps))
	usedTPVars := make(map[string]bool, len(tps))
	usedCloneFields := make(map[string]bool, len(tps)*2)
	usedCloneMethods := make(map[string]bool, len(tps)*2)
	for _, tp := range tps {
		tpSet[tp.name] = true
		tpGenVars[tp.name] = uniqueIdent("gen"+tp.name, usedTPVars)
		tpCloneFields[tp.name] = uniqueIdent("clone"+tp.name, usedCloneFields)
		tpNoCloneFields[tp.name] = uniqueIdent("noClone"+tp.name, usedCloneFields)
		tpWithCloneMethods[tp.name] = uniqueIdent("WithClone"+exportIdent(tp.name), usedCloneMethods)
		tpNoCloneMethods[tp.name] = uniqueIdent("NoClone"+exportIdent(tp.name), usedCloneMethods)
	}
	g.typeParamGenVars = tpGenVars
	defer func() { g.typeParamGenVars = nil }()

	// Validate -skip-methods and -custom-args entries against the actual interface method set.
	skipSet := g.skipMethods[ifaceName]
	customSet := g.customArgs[ifaceName]
	ifaceMethodNames := make(map[string]bool, iface.NumMethods())
	for fn := range iface.Methods() {
		ifaceMethodNames[fn.Name()] = true
	}
	for mname := range skipSet {
		if !ifaceMethodNames[mname] {
			return fmt.Errorf("homun gen: -skip-methods: method %s.%s does not exist", ifaceName, mname)
		}
	}
	for mname := range customSet {
		if !ifaceMethodNames[mname] {
			return fmt.Errorf("homun gen: -custom-args: method %s.%s does not exist", ifaceName, mname)
		}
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

	// Avoid shadowing when the interface itself or one of its type parameters is named "M".
	modelTP := "M"
	if ifaceName == modelTP || tpSet[modelTP] {
		modelTP = "Model"
		for i := 2; ifaceName == modelTP || tpSet[modelTP]; i++ {
			modelTP = fmt.Sprintf("Model%d", i)
		}
	}

	// Pick safe local/receiver names that never collide with interface type parameters (e.g., `type Lower[a any] interface`).
	safeVar := func(base, fallback string) string {
		if !tpSet[base] {
			return base
		}
		name := fallback
		for i := 2; tpSet[name]; i++ {
			name = fmt.Sprintf("%s%d", fallback, i)
		}
		return name
	}
	actRecv := safeVar("a", "act")
	bRecv := safeVar("b", "bld")
	mVar := safeVar("m", "mdl")
	sVar := safeVar("s", "src")
	sutVar := safeVar("sut", "target")
	argsVar := safeVar("args", "callArg")
	descVar := safeVar("desc", "obsDesc")
	specVar := safeVar("spec", "modelSpec")

	allDecl := formatTypeParamDeclWithExtra(tps, modelTP+" any")
	allArgs := formatTypeParamArgsWithExtra(tps, modelTP)

	ifaceExpr := g.namedTypeExpr(ifaceName, tps)
	statefulAlias := g.imports.add("github.com/ironpark/homun/stateful", "stateful")

	methods := make([]methodIR, 0, iface.NumMethods())
	hasCustomArgs := false
	needsFmt := false
	for fn := range iface.Methods() {
		if skipSet[fn.Name()] {
			continue
		}
		if !fn.Exported() && !g.samePkg {
			return fmt.Errorf("homun gen: %s.%s is unexported and cannot be invoked from package %s", ifaceName, fn.Name(), g.outPkg)
		}
		sig := fn.Type().(*types.Signature)
		if sig.Variadic() {
			return fmt.Errorf("homun gen: %s.%s: variadic methods are not supported (skip with -skip-methods=%s)", ifaceName, fn.Name(), fn.Name())
		}

		isCustom := customSet[fn.Name()]
		if isCustom {
			hasCustomArgs = true
		}

		mir := methodIR{name: fn.Name(), customArgs: isCustom}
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
			pname := v.Name()
			if pname == "" || pname == "_" {
				pname = fmt.Sprintf("arg%d", p-startIdx)
			}
			fname := uniqueIdent(exportIdent(pname), usedFieldNames)

			var genExpr string
			var cloneable bool
			if isCustom {
				// Custom-arg methods allow arbitrary parameter types (e.g. io.Reader, func(...));
				// still snapshot cloneable mutable params (even when Prepare is set) so SUT mutations
				// never corrupt Action.args or bypass WithClone<T>.
				cloneable = g.isMutableType(v.Type(), map[types.Type]bool{}) &&
					g.validateCloneableType(v.Type(), map[types.Type]bool{}, 0) == nil
			} else {
				if err := validateStatefulParamType(v.Type(), map[types.Type]bool{}); err != nil {
					return fmt.Errorf("homun gen: %s.%s param %d: %w (or use -custom-args=%s / -skip-methods=%s)",
						ifaceName, fn.Name(), p, err, fn.Name(), fn.Name())
				}
				if g.isMutableType(v.Type(), map[types.Type]bool{}) {
					if err := g.validateCloneableType(v.Type(), map[types.Type]bool{}, 0); err != nil {
						return fmt.Errorf("homun gen: %s.%s param %d: %w (or use -custom-args=%s / -skip-methods=%s)",
							ifaceName, fn.Name(), p, err, fn.Name(), fn.Name())
					}
					cloneable = true
				}
				var err error
				genExpr, err = g.genExprForType(v.Type(), FieldTag{}, map[types.Type]bool{}, false)
				if err != nil {
					return fmt.Errorf("homun gen: %s.%s param %s: %w (or use -custom-args=%s / -skip-methods=%s)",
						ifaceName, fn.Name(), pname, err, fn.Name(), fn.Name())
				}
			}
			mir.params = append(mir.params, paramIR{
				name:      pname,
				fieldName: fname,
				typeExpr:  g.typeString(v.Type()),
				rawType:   v.Type(),
				genExpr:   genExpr,
				cloneable: cloneable,
			})
		}

		usedResultNames := map[string]bool{mVar: true, argsVar: true, "callArgs": true, actRecv: true, sutVar: true, descVar: true}
		rTuple := sig.Results()
		for r := range rTuple.Len() {
			v := rTuple.At(r)
			if err := g.checkVisibleFromOutPkg(v.Type(), map[types.Type]bool{}); err != nil {
				return fmt.Errorf("homun gen: %s.%s result %d: %w", ifaceName, fn.Name(), r, err)
			}
			isErr := isErrorType(v.Type())
			if !isErr {
				unaliasedRes := types.Unalias(v.Type())
				if _, isTP := unaliasedRes.(*types.TypeParam); !isTP {
					if _, isIface := unaliasedRes.Underlying().(*types.Interface); isIface {
						return fmt.Errorf("homun gen: %s.%s result %d (%s): interface/handle return types are not supported (skip with -skip-methods=%s)",
							ifaceName, fn.Name(), r, v.Type(), fn.Name())
					}
				}
				if err := g.validateCloneableType(v.Type(), map[types.Type]bool{}, 0); err != nil {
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
				cloneable: !isErr && g.isMutableType(v.Type(), map[types.Type]bool{}),
			})
		}
		if len(mir.results) > 0 {
			needsFmt = true
		} else {
			for _, p := range mir.params {
				if !isFuncType(p.rawType) {
					needsFmt = true
					break
				}
			}
		}
		methods = append(methods, mir)
	}
	if len(methods) == 0 {
		return fmt.Errorf("homun gen: interface %q has no remaining methods after -skip-methods", ifaceName)
	}

	needsValidate := len(tps) > 0 || hasCustomArgs
	if needsValidate {
		needsFmt = true
	}

	var fmtAlias string
	if needsFmt {
		fmtAlias = g.imports.add("fmt", "fmt")
	}

	var mutableHelperName string
	var reflectAlias string
	if len(tps) > 0 {
		mutableHelperName = g.ensureMutableReflectHelper(ifaceName)
		reflectAlias = g.imports.add("reflect", "reflect")
	}

	// 1. Emit per-method Args structs (carrying interface type params uniformly when generic).
	for _, m := range methods {
		argsType := ifaceName + m.name + "Args"
		if err := g.declareTopLevel(argsType); err != nil {
			return err
		}
		if err := g.declareTopLevel(ifaceName + m.name + "Action"); err != nil {
			return err
		}
		fmt.Fprintf(b, "// %s holds generated arguments for %s.%s.\n", argsType, ifaceName, m.name)
		fmt.Fprintf(b, "type %s%s struct {\n", argsType, tpDecl)
		for _, p := range m.params {
			fmt.Fprintf(b, "\t%s %s\n", p.fieldName, p.typeExpr)
		}
		fmt.Fprintf(b, "}\n\n")
	}

	// 2. Emit <Iface>Model[..., M any] specification interface.
	modelIface := ifaceName + "Model"
	fmt.Fprintf(b, "// %s defines the reference model specification for %s.\n", modelIface, ifaceName)
	fmt.Fprintf(b, "type %s%s interface {\n", modelIface, allDecl)
	fmt.Fprintf(b, "\tInitSUT() %s\n", ifaceExpr)
	fmt.Fprintf(b, "\tInitModel() %s\n", modelTP)
	for _, m := range methods {
		argsExpr := ifaceName + m.name + "Args" + tpArgs
		var sigParams []string
		sigParams = append(sigParams, "m *"+modelTP)
		if len(m.params) > 0 {
			sigParams = append(sigParams, "args "+argsExpr)
		}
		for _, r := range m.results {
			sigParams = append(sigParams, fmt.Sprintf("%s %s", r.name, r.typeExpr))
		}
		fmt.Fprintf(b, "\tModel%s(%s) error\n", m.name, strings.Join(sigParams, ", "))
	}
	fmt.Fprintf(b, "}\n\n")

	// 3. Emit per-method Action & immutable Observation types.
	for _, m := range methods {
		argsExpr := ifaceName + m.name + "Args" + tpArgs
		actType := ifaceName + m.name + "Action"

		fmt.Fprintf(b, "type %s%s struct {\n", actType, allDecl)
		fmt.Fprintf(b, "\tspec %s%s\n", modelIface, allArgs)
		fmt.Fprintf(b, "\tpre  func(%s, %s) bool\n", modelTP, argsExpr)
		if m.customArgs {
			fmt.Fprintf(b, "\tprepare func(%s) %s\n", argsExpr, argsExpr)
		}
		for _, tp := range tps {
			fmt.Fprintf(b, "\t%s func(%s) %s\n", tpCloneFields[tp.name], tp.name, tp.name)
		}
		fmt.Fprintf(b, "\targs %s\n", argsExpr)
		fmt.Fprintf(b, "}\n\n")

		if len(m.params) == 0 {
			fmt.Fprintf(b, "func (%s %s%s) String() string { return %q }\n\n", actRecv, actType, allArgs, m.name+"()")
		} else {
			var placeholders, vals []string
			for _, p := range m.params {
				// Avoid fmt.Sprintf("%#v", fn) which triggers `go vet` printf error on func values.
				if isFuncType(p.rawType) {
					placeholders = append(placeholders, "<func>")
					continue
				}
				placeholders = append(placeholders, "%#v")
				vals = append(vals, actRecv+".args."+p.fieldName)
			}
			if len(vals) == 0 {
				fmt.Fprintf(b, "func (%s %s%s) String() string { return %q }\n\n",
					actRecv, actType, allArgs, m.name+"("+strings.Join(placeholders, ", ")+")")
			} else {
				fmt.Fprintf(b, "func (%s %s%s) String() string {\n\treturn %s.Sprintf(%q, %s)\n}\n\n",
					actRecv, actType, allArgs, fmtAlias, m.name+"("+strings.Join(placeholders, ", ")+")", strings.Join(vals, ", "))
			}
		}

		fmt.Fprintf(b, "func (%s %s%s) Pre(%s %s) bool {\n", actRecv, actType, allArgs, mVar, modelTP)
		fmt.Fprintf(b, "\tif %s.pre != nil {\n\t\treturn %s.pre(%s, %s.args)\n\t}\n\treturn true\n}\n\n", actRecv, actRecv, mVar, actRecv)

		fmt.Fprintf(b, "func (%s %s%s) Invoke(%s %s) %s.Observation[%s] {\n", actRecv, actType, allArgs, sutVar, ifaceExpr, statefulAlias, modelTP)
		argBase := actRecv + ".args"
		if m.customArgs {
			fmt.Fprintf(b, "\tcallArgs := %s.args\n", actRecv)
			fmt.Fprintf(b, "\tif %s.prepare != nil {\n\t\tcallArgs = %s.prepare(callArgs)\n\t}\n", actRecv, actRecv)
			argBase = "callArgs"
		}
		var callArgs []string
		if m.hasCtx {
			ctxAlias := g.imports.add("context", "context")
			callArgs = append(callArgs, ctxAlias+".Background()")
		}
		for _, p := range m.params {
			argExpr := argBase + "." + p.fieldName
			// Always deep-clone cloneable mutable inputs (including generic type params with WithClone<P>)
			// even when Prepare<Method> is set, so Prepare only needs to rebuild non-cloneable handles
			// (e.g. io.Reader) without accidentally bypassing deep-cloning on other fields.
			if p.cloneable {
				argExpr = g.deepCloneExpr(argExpr, p.rawType, 0, actRecv, tpCloneFields)
			}
			callArgs = append(callArgs, argExpr)
		}
		if len(m.results) == 0 {
			fmt.Fprintf(b, "\t%s.%s(%s)\n", sutVar, m.name, strings.Join(callArgs, ", "))
			fmt.Fprintf(b, "\t%s := \"ok\"\n", descVar)
		} else {
			var lhs []string
			for _, r := range m.results {
				lhs = append(lhs, r.name)
			}
			fmt.Fprintf(b, "\t%s := %s.%s(%s)\n", strings.Join(lhs, ", "), sutVar, m.name, strings.Join(callArgs, ", "))
			for _, r := range m.results {
				if r.cloneable {
					fmt.Fprintf(b, "\t%s = %s\n", r.name, g.deepCloneExpr(r.name, r.rawType, 0, actRecv, tpCloneFields))
				}
			}
			var rPlaceholders, rVals []string
			for _, r := range m.results {
				rPlaceholders = append(rPlaceholders, "%v")
				rVals = append(rVals, r.name)
			}
			fmt.Fprintf(b, "\t%s := %s.Sprintf(%q, %s)\n", descVar, fmtAlias, "("+strings.Join(rPlaceholders, ", ")+")", strings.Join(rVals, ", "))
		}

		var modelCallArgs []string
		modelCallArgs = append(modelCallArgs, mVar)
		if len(m.params) > 0 {
			modelCallArgs = append(modelCallArgs, actRecv+".args")
		}
		for _, r := range m.results {
			modelCallArgs = append(modelCallArgs, r.name)
		}
		fmt.Fprintf(b, "\treturn %s.Observe(%s, func(%s *%s) error {\n\t\treturn %s.spec.Model%s(%s)\n\t})\n}\n\n",
			statefulAlias, descVar, mVar, modelTP, actRecv, m.name, strings.Join(modelCallArgs, ", "))
	}

	// 4. Emit <Iface>SuiteBuilder[..., M any] with compile-time typo-safe hooks.
	builderType := ifaceName + "SuiteBuilder"
	fmt.Fprintf(b, "// %s builds sequential and parallel stateful configs for %s.\n", builderType, ifaceName)
	fmt.Fprintf(b, "type %s%s struct {\n", builderType, allDecl)
	fmt.Fprintf(b, "\tspec           %s%s\n", modelIface, allArgs)
	fmt.Fprintf(b, "\tmaxSteps       int\n")
	fmt.Fprintf(b, "\tcloseSUT       func(%s)\n", ifaceExpr)
	fmt.Fprintf(b, "\tcheckInvariant func(%s, %s) error\n", ifaceExpr, modelTP)
	fmt.Fprintf(b, "\tafterStep      func(*%s.T, %s, %s)\n", g.homunAlias, ifaceExpr, modelTP)
	for _, tp := range tps {
		fmt.Fprintf(b, "\t%s func(%s) %s\n", tpCloneFields[tp.name], tp.name, tp.name)
		fmt.Fprintf(b, "\t%s bool\n", tpNoCloneFields[tp.name])
	}
	for _, m := range methods {
		argsExpr := ifaceName + m.name + "Args" + tpArgs
		fmt.Fprintf(b, "\tgen%s    func(%s) %s.Gen[%s]\n", m.name, modelTP, g.homunAlias, argsExpr)
		fmt.Fprintf(b, "\tpre%s    func(%s, %s) bool\n", m.name, modelTP, argsExpr)
		if m.customArgs {
			fmt.Fprintf(b, "\tprepare%s func(%s) %s\n", m.name, argsExpr, argsExpr)
		}
		fmt.Fprintf(b, "\tweight%s int\n", m.name)
	}
	fmt.Fprintf(b, "}\n\n")

	// Constructor parameter list: spec, then per-type-param Gen[P], then per-custom-args method generator.
	ctorParams := []string{fmt.Sprintf("%s %s%s", specVar, modelIface, allArgs)}
	for _, tp := range tps {
		ctorParams = append(ctorParams, fmt.Sprintf("%s %s.Gen[%s]", tpGenVars[tp.name], g.homunAlias, tp.name))
	}
	usedCtorParams := make(map[string]bool, len(tps)+len(methods)+1)
	usedCtorParams[specVar] = true
	for _, tp := range tps {
		usedCtorParams[tpGenVars[tp.name]] = true
	}
	customParamVar := make(map[string]string)
	for _, m := range methods {
		if m.customArgs {
			argsExpr := ifaceName + m.name + "Args" + tpArgs
			pvar := uniqueIdent("gen"+m.name, usedCtorParams)
			customParamVar[m.name] = pvar
			ctorParams = append(ctorParams, fmt.Sprintf("%s func(%s) %s.Gen[%s]", pvar, modelTP, g.homunAlias, argsExpr))
		}
	}

	fmt.Fprintf(b, "// New%sSuite initializes a %s with default argument generators.\n", ifaceName, builderType)
	fmt.Fprintf(b, "func New%sSuite%s(%s) *%s%s {\n", ifaceName, allDecl, strings.Join(ctorParams, ", "), builderType, allArgs)
	fmt.Fprintf(b, "\treturn &%s%s{\n", builderType, allArgs)
	fmt.Fprintf(b, "\t\tspec:     %s,\n", specVar)
	fmt.Fprintf(b, "\t\tmaxSteps: 50,\n")
	for _, m := range methods {
		argsExpr := ifaceName + m.name + "Args" + tpArgs
		fmt.Fprintf(b, "\t\tweight%s: 1,\n", m.name)
		if m.customArgs {
			fmt.Fprintf(b, "\t\tgen%s: %s,\n", m.name, customParamVar[m.name])
		} else if len(m.params) == 0 {
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			fmt.Fprintf(b, "\t\tgen%s: func(%s) %s.Gen[%s] { return %s.Const(%s{}) },\n", m.name, modelTP, g.homunAlias, argsExpr, genAlias, argsExpr)
		} else {
			fmt.Fprintf(b, "\t\tgen%s: func(%s) %s.Gen[%s] {\n", m.name, modelTP, g.homunAlias, argsExpr)
			fmt.Fprintf(b, "\t\t\treturn %s.Custom(func(%s *%s.Source) %s {\n", g.homunAlias, sVar, g.homunAlias, argsExpr)
			fmt.Fprintf(b, "\t\t\t\treturn %s{\n", argsExpr)
			for _, p := range m.params {
				fmt.Fprintf(b, "\t\t\t\t\t%s: %s.Draw(%s),\n", p.fieldName, sVar, p.genExpr)
			}
			fmt.Fprintf(b, "\t\t\t\t}\n\t\t\t})\n\t\t},\n")
		}
	}
	fmt.Fprintf(b, "\t}\n}\n\n")

	fmt.Fprintf(b, "func (%s *%s%s) MaxSteps(n int) *%s%s { %s.maxSteps = n; return %s }\n", bRecv, builderType, allArgs, builderType, allArgs, bRecv, bRecv)
	fmt.Fprintf(b, "func (%s *%s%s) CloseSUT(fn func(%s)) *%s%s { %s.closeSUT = fn; return %s }\n", bRecv, builderType, allArgs, ifaceExpr, builderType, allArgs, bRecv, bRecv)
	fmt.Fprintf(b, "func (%s *%s%s) CheckInvariant(fn func(%s, %s) error) *%s%s { %s.checkInvariant = fn; return %s }\n", bRecv, builderType, allArgs, ifaceExpr, modelTP, builderType, allArgs, bRecv, bRecv)
	fmt.Fprintf(b, "func (%s *%s%s) AfterStep(fn func(*%s.T, %s, %s)) *%s%s { %s.afterStep = fn; return %s }\n\n", bRecv, builderType, allArgs, g.homunAlias, ifaceExpr, modelTP, builderType, allArgs, bRecv, bRecv)

	for _, tp := range tps {
		fmt.Fprintf(b, "// %s configures a deep-clone function for generic type parameter %s on SUT inputs and outputs.\n", tpWithCloneMethods[tp.name], tp.name)
		fmt.Fprintf(b, "func (%s *%s%s) %s(fn func(%s) %s) *%s%s { %s.%s = fn; %s.%s = false; return %s }\n",
			bRecv, builderType, allArgs, tpWithCloneMethods[tp.name], tp.name, tp.name, builderType, allArgs, bRecv, tpCloneFields[tp.name], bRecv, tpNoCloneFields[tp.name], bRecv)
		fmt.Fprintf(b, "// %s explicitly opts out of cloning generic type parameter %s (caller guarantees no mutation).\n", tpNoCloneMethods[tp.name], tp.name)
		fmt.Fprintf(b, "func (%s *%s%s) %s() *%s%s { %s.%s = nil; %s.%s = true; return %s }\n\n",
			bRecv, builderType, allArgs, tpNoCloneMethods[tp.name], builderType, allArgs, bRecv, tpCloneFields[tp.name], bRecv, tpNoCloneFields[tp.name], bRecv)
	}

	for _, m := range methods {
		argsExpr := ifaceName + m.name + "Args" + tpArgs
		fmt.Fprintf(b, "func (%s *%s%s) With%sArgs(fn func(%s) %s.Gen[%s]) *%s%s { %s.gen%s = fn; return %s }\n",
			bRecv, builderType, allArgs, m.name, modelTP, g.homunAlias, argsExpr, builderType, allArgs, bRecv, m.name, bRecv)
		fmt.Fprintf(b, "func (%s *%s%s) Pre%s(fn func(%s, %s) bool) *%s%s { %s.pre%s = fn; return %s }\n",
			bRecv, builderType, allArgs, m.name, modelTP, argsExpr, builderType, allArgs, bRecv, m.name, bRecv)
		if m.customArgs {
			fmt.Fprintf(b, "// Prepare%s transforms a copy of args right before invoking sut.%s on every retry (e.g. rebuilding a fresh io.Reader).\n", m.name, m.name)
			fmt.Fprintf(b, "func (%s *%s%s) Prepare%s(fn func(%s) %s) *%s%s { %s.prepare%s = fn; return %s }\n",
				bRecv, builderType, allArgs, m.name, argsExpr, argsExpr, builderType, allArgs, bRecv, m.name, bRecv)
		}
		fmt.Fprintf(b, "func (%s *%s%s) Weight%s(w int) *%s%s { %s.weight%s = w; return %s }\n\n",
			bRecv, builderType, allArgs, m.name, builderType, allArgs, bRecv, m.name, bRecv)
	}

	if needsValidate {
		fmt.Fprintf(b, "// Validate checks that all required custom argument generators and mutable generic type cloners are configured.\n")
		fmt.Fprintf(b, "func (%s *%s%s) Validate() error {\n", bRecv, builderType, allArgs)
		for _, m := range methods {
			if m.customArgs {
				fmt.Fprintf(b, "\tif %s.gen%s == nil {\n\t\treturn %s.Errorf(\"homun: %s: custom arg generator for %s is nil\")\n\t}\n",
					bRecv, m.name, fmtAlias, builderType, m.name)
			}
		}
		for _, tp := range tps {
			fmt.Fprintf(b, "\tif %s.%s == nil && !%s.%s && %s(%s.TypeFor[%s](), map[%s.Type]bool{}) {\n",
				bRecv, tpCloneFields[tp.name], bRecv, tpNoCloneFields[tp.name], mutableHelperName, reflectAlias, tp.name, reflectAlias)
			fmt.Fprintf(b, "\t\treturn %s.Errorf(\"homun: %s: type parameter %s (%%v) is mutable; configure %s(...) or opt out with %s()\", %s.TypeFor[%s]())\n\t}\n",
				fmtAlias, builderType, tp.name, tpWithCloneMethods[tp.name], tpNoCloneMethods[tp.name], reflectAlias, tp.name)
		}
		fmt.Fprintf(b, "\treturn nil\n}\n\n")
	}

	fmt.Fprintf(b, "// Config returns a sequential stateful.Config ready for stateful.Run or stateful.Property.\n")
	fmt.Fprintf(b, "func (%s *%s%s) Config() %s.Config[%s, %s] {\n", bRecv, builderType, allArgs, statefulAlias, ifaceExpr, modelTP)
	if needsValidate {
		fmt.Fprintf(b, "\tif err := %s.Validate(); err != nil {\n\t\tpanic(err)\n\t}\n", bRecv)
	}
	fmt.Fprintf(b, "\treturn %s.Config[%s, %s]{\n", statefulAlias, ifaceExpr, modelTP)
	fmt.Fprintf(b, "\t\tMaxSteps:       %s.maxSteps,\n", bRecv)
	fmt.Fprintf(b, "\t\tNewSUT:         %s.spec.InitSUT,\n", bRecv)
	fmt.Fprintf(b, "\t\tCloseSUT:       %s.closeSUT,\n", bRecv)
	fmt.Fprintf(b, "\t\tNewModel:       %s.spec.InitModel,\n", bRecv)
	fmt.Fprintf(b, "\t\tCheckInvariant: %s.checkInvariant,\n", bRecv)
	fmt.Fprintf(b, "\t\tAfterStep:      %s.afterStep,\n", bRecv)
	fmt.Fprintf(b, "\t\tActions: []%s.ActionSpec[%s, %s]{\n", statefulAlias, ifaceExpr, modelTP)
	for _, m := range methods {
		argsExpr := ifaceName + m.name + "Args" + tpArgs
		actType := ifaceName + m.name + "Action"
		fmt.Fprintf(b, "\t\t\t%s.Spec(%q, %s.weight%s, func(%s %s) %s.Gen[%s%s] {\n", statefulAlias, m.name, bRecv, m.name, mVar, modelTP, g.homunAlias, actType, allArgs)
		fmt.Fprintf(b, "\t\t\t\treturn %s.gen%s(%s).Map(func(%s %s) %s%s {\n", bRecv, m.name, mVar, argsVar, argsExpr, actType, allArgs)
		var fieldsInit []string
		fieldsInit = append(fieldsInit, fmt.Sprintf("spec: %s.spec", bRecv), fmt.Sprintf("pre: %s.pre%s", bRecv, m.name))
		if m.customArgs {
			fieldsInit = append(fieldsInit, fmt.Sprintf("prepare: %s.prepare%s", bRecv, m.name))
		}
		for _, tp := range tps {
			cf := tpCloneFields[tp.name]
			fieldsInit = append(fieldsInit, fmt.Sprintf("%s: %s.%s", cf, bRecv, cf))
		}
		fieldsInit = append(fieldsInit, fmt.Sprintf("args: %s", argsVar))
		fmt.Fprintf(b, "\t\t\t\t\treturn %s%s{%s}\n", actType, allArgs, strings.Join(fieldsInit, ", "))
		fmt.Fprintf(b, "\t\t\t\t})\n\t\t\t}),\n")
	}
	fmt.Fprintf(b, "\t\t},\n\t}\n}\n\n")

	fmt.Fprintf(b, "// ParallelConfig wraps Config() into a stateful.ParallelConfig ready for stateful.RunParallel.\n")
	fmt.Fprintf(b, "func (%s *%s%s) ParallelConfig(clone func(%s) %s) %s.ParallelConfig[%s, %s] {\n", bRecv, builderType, allArgs, modelTP, modelTP, statefulAlias, ifaceExpr, modelTP)
	fmt.Fprintf(b, "\treturn %s.ParallelConfig[%s, %s]{\n", statefulAlias, ifaceExpr, modelTP)
	fmt.Fprintf(b, "\t\tConfig:     %s.Config(),\n", bRecv)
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
	if _, isTP := unaliased.(*types.TypeParam); isTP {
		return nil
	}
	visitKey := unaliased
	if named, ok := unaliased.(*types.Named); ok {
		visitKey = named.Origin()
	}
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
		return validateStatefulParamType(u.Elem(), visiting)
	case *types.Slice:
		return validateStatefulParamType(u.Elem(), visiting)
	case *types.Array:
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
		(pkg == "net/netip" && (name == "Addr" || name == "Prefix" || name == "AddrPort"))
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
	for method := range mset.Methods() {
		name := method.Obj().Name()
		if name == "Lock" {
			hasLock = true
		} else if name == "Unlock" {
			hasUnlock = true
		}
	}
	return hasLock && hasUnlock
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
func (g *generator) validateCloneableType(t types.Type, visiting map[types.Type]bool, depth int) error {
	if t == nil || isWellKnownImmutable(t) {
		return nil
	}
	if depth > maxAutoCloneDepth && g.isMutableType(t, map[types.Type]bool{}) {
		return fmt.Errorf("type %s exceeds maximum automatic deep-clone nesting depth (%d)", g.typeString(t), maxAutoCloneDepth)
	}
	u := types.Unalias(t)
	if _, isTP := u.(*types.TypeParam); isTP {
		// Generic type parameters are guarded at Config()/Validate() time via reflect.TypeFor[P](),
		// and cloned via WithClone<P> when provided.
		return nil
	}
	if isNoCopyType(u) {
		return fmt.Errorf("type %s contains a non-copyable lock/sync value and cannot be safely snapshotted", g.typeString(t))
	}
	visitKey := u
	if named, ok := u.(*types.Named); ok {
		visitKey = named.Origin()
	}
	if visiting[visitKey] {
		return fmt.Errorf("recursive type %s cannot be deeply snapshotted automatically", g.typeString(t))
	}
	visiting[visitKey] = true
	defer delete(visiting, visitKey)

	switch x := u.Underlying().(type) {
	case *types.Basic:
		return nil
	case *types.Pointer:
		return g.validateCloneableType(x.Elem(), visiting, depth+1)
	case *types.Slice:
		return g.validateCloneableType(x.Elem(), visiting, depth+1)
	case *types.Array:
		return g.validateCloneableType(x.Elem(), visiting, depth+1)
	case *types.Map:
		if g.isConcreteMutableType(x.Key(), map[types.Type]bool{}) {
			return fmt.Errorf("map key type %s in %s is mutable and cannot be safely snapshotted", g.typeString(x.Key()), g.typeString(t))
		}
		return g.validateCloneableType(x.Elem(), visiting, depth+1)
	case *types.Struct:
		for f := range x.Fields() {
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
			if err := g.validateCloneableType(f.Type(), visiting, depth+1); err != nil {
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

// isConcreteMutableType reports whether t is definitely mutable without counting generic type parameters.
func (g *generator) isConcreteMutableType(t types.Type, seen map[types.Type]bool) bool {
	if t == nil || isWellKnownImmutable(t) {
		return false
	}
	u := types.Unalias(t)
	if _, isTP := u.(*types.TypeParam); isTP {
		return false
	}
	if seen[u] {
		return false
	}
	seen[u] = true
	switch x := u.Underlying().(type) {
	case *types.Slice, *types.Map, *types.Pointer:
		return true
	case *types.Array:
		return g.isConcreteMutableType(x.Elem(), seen)
	case *types.Struct:
		for f := range x.Fields() {
			if f.Name() == "_" {
				continue
			}
			if !f.Exported() && (!g.samePkg || f.Pkg() == nil || f.Pkg().Path() != g.srcPkg.Path()) {
				continue
			}
			if g.isConcreteMutableType(f.Type(), seen) {
				return true
			}
		}
		return false
	default:
		return false
	}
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
	if t == nil || isWellKnownImmutable(t) {
		return false
	}
	u := types.Unalias(t)
	if _, isTP := u.(*types.TypeParam); isTP {
		return true
	}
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
		for f := range x.Fields() {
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
		keyMut := g.isMutableType(x.Key(), map[types.Type]bool{})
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
			if !f.Exported() && (!g.samePkg || f.Pkg() == nil || f.Pkg().Path() != g.srcPkg.Path()) {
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
