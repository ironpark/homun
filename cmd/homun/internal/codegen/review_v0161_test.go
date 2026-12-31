package codegen

import (
	"go/types"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

func TestIsSyntheticTestMain(t *testing.T) {
	if isSyntheticTestMain(nil) {
		t.Fatal("nil package must not be classified as synthetic testmain")
	}
	synth := &packages.Package{
		ID:      "example.com/pkg.test",
		Name:    "main",
		GoFiles: []string{"/tmp/go-build/_testmain.go"},
	}
	if !isSyntheticTestMain(synth) {
		t.Fatal("expected _testmain.go package to be synthetic testmain")
	}
	realMain := &packages.Package{
		ID:      "example.test",
		Name:    "main",
		GoFiles: []string{"/src/example.test/main.go"},
	}
	if isSyntheticTestMain(realMain) {
		t.Fatal("real package main in module example.test must NOT be skipped")
	}
}

func TestExtractFileBuildConstraintBlockComment(t *testing.T) {
	src := []byte("/*\npackage fake\n*/\n//go:build linux\n\npackage real\n")
	expr, raw, err := extractFileBuildConstraint(src)
	if err != nil {
		t.Fatalf("extractFileBuildConstraint: %v", err)
	}
	if expr == nil || !strings.Contains(raw, "linux") {
		t.Fatalf("expected linux build constraint after block comment, got expr=%v raw=%q", expr, raw)
	}
}

func TestSubstituteTypeParamsCompositeTypes(t *testing.T) {
	tpE := types.NewTypeParam(types.NewTypeName(0, nil, "E", nil), types.Universe.Lookup("any").Type())
	tpT := types.NewTypeParam(types.NewTypeName(0, nil, "T", nil), types.Universe.Lookup("any").Type())
	tpMap := map[*types.TypeParam]types.Type{tpE: tpT}

	// Anonymous struct
	st := types.NewStruct([]*types.Var{
		types.NewField(0, nil, "Item", tpE, false),
	}, []string{`json:"item"`})
	gotSt := substituteTypeParams(st, tpMap).(*types.Struct)
	if gotSt.Field(0).Type() != tpT || gotSt.Tag(0) != `json:"item"` {
		t.Fatalf("struct substitution failed: field=%v tag=%q", gotSt.Field(0).Type(), gotSt.Tag(0))
	}

	// Signature
	sig := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewVar(0, nil, "x", tpE)),
		types.NewTuple(types.NewVar(0, nil, "r", types.NewSlice(tpE))),
		false,
	)
	gotSig := substituteTypeParams(sig, tpMap).(*types.Signature)
	if gotSig.Params().At(0).Type() != tpT {
		t.Fatalf("sig param substitution failed: %v", gotSig.Params().At(0).Type())
	}
	if sl, ok := gotSig.Results().At(0).Type().(*types.Slice); !ok || sl.Elem() != tpT {
		t.Fatalf("sig result substitution failed: %v", gotSig.Results().At(0).Type())
	}

	// Interface
	iface := types.NewInterfaceType([]*types.Func{
		types.NewFunc(0, nil, "Get", types.NewSignatureType(nil, nil, nil, nil, types.NewTuple(types.NewVar(0, nil, "", tpE)), false)),
	}, nil)
	iface.Complete()
	gotIface := substituteTypeParams(iface, tpMap).(*types.Interface)
	mSig := gotIface.ExplicitMethod(0).Type().(*types.Signature)
	if mSig.Results().At(0).Type() != tpT {
		t.Fatalf("interface method substitution failed: %v", mSig.Results().At(0).Type())
	}
}

func TestHasNoCopyLockAtomicValueAndDAGMemoization(t *testing.T) {
	// Direct atomic.Value struct check via synthetic sync/atomic package.
	atomicPkg := types.NewPackage("sync/atomic", "atomic")
	valObj := types.NewTypeName(0, atomicPkg, "Value", nil)
	valNamed := types.NewNamed(valObj, types.NewStruct(nil, nil), nil)
	if _, bad := hasNoCopyLock(valNamed, map[string]bool{}); !bad {
		t.Fatal("expected sync/atomic.Value to be classified as no-copy")
	}

	// Deep 25-level diamond DAG completes instantly with memoization (2^25 uncached would hang).
	cur := types.Type(types.Universe.Lookup("int").Type())
	for i := range 25 {
		f1 := types.NewField(0, nil, "A", cur, false)
		f2 := types.NewField(0, nil, "B", cur, false)
		tn := types.NewTypeName(0, nil, "D"+string(rune('A'+i)), nil)
		cur = types.NewNamed(tn, types.NewStruct([]*types.Var{f1, f2}, nil), nil)
	}
	g := &generator{
		noCopyLockCache:  make(map[types.Type]noCopyLockResult),
		ptrOnlyLockCache: make(map[types.Type]bool),
	}
	if reason, bad := hasNoCopyLockMemo(cur, map[string]bool{}, g.noCopyLockCache, g.ptrOnlyLockCache); bad {
		t.Fatalf("unexpected no-copy on pure int DAG: %s", reason)
	}
	if g.isMutableType(cur, map[types.Type]bool{}) {
		t.Fatal("unexpected mutable on pure int DAG")
	}
}
