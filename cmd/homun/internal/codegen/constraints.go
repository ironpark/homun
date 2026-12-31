package codegen

import (
	"fmt"
	"go/constant"
	"go/token"
	"go/types"
	"time"
)

// FieldConstraint is the typed intermediate representation for per-field generator
// constraints parsed from `github.com/ironpark/homun/spec` declarations.
type FieldConstraint struct {
	Pos      token.Position // source position of the spec rule
	WrapElem bool           // true when targeting pointee via spec.Elem or sql.Null[T] inner via spec.NullElem
	Ignore   bool

	HasMin   bool
	MinConst constant.Value
	HasMax   bool
	MaxConst constant.Value

	HasComplexRange bool
	ComplexMinReal  constant.Value
	ComplexMaxReal  constant.Value
	ComplexMinImag  constant.Value
	ComplexMaxImag  constant.Value

	HasTimeMin bool
	TimeMin    time.Time
	HasTimeMax bool
	TimeMax    time.Time

	HasMinLen bool
	MinLen    int
	HasMaxLen bool
	MaxLen    int

	HasRegex bool
	Regex    string

	HasOneOf   bool
	OneOfConst []constant.Value

	// Custom generator function reference preserving full package qualification
	// and optional (explicit or inferred) generic type arguments.
	CustomIdent        string
	CustomPkg          string
	CustomPkgName      string
	CustomTypeArgTypes []types.Type
}

// HasAnyConstraint reports whether any value/length/pattern/oneof/complex constraint is set.
func (fc FieldConstraint) HasAnyConstraint() bool {
	return fc.HasMin || fc.HasMax ||
		fc.HasComplexRange ||
		fc.HasTimeMin || fc.HasTimeMax ||
		fc.HasMinLen || fc.HasMaxLen ||
		fc.HasRegex || fc.HasOneOf
}

// structTarget represents one struct generator target declared via `spec.Struct` or `spec.PtrStruct`.
type structTarget struct {
	stem            string                  // generated identifier stem (e.g. "Order", or renamed via spec.Name)
	nodeLabel       string                  // Source.Node label (canonical declared name for tape stability)
	obj             *types.TypeName         // target type object (may be an alias or named type)
	typ             types.Type              // target type (preserves alias if targeted via alias, or concrete instantiation)
	constraints     map[int]FieldConstraint // field index -> effective constraint
	skipUnexported  bool                    // opt-in via spec.SkipUnexported() for external plain-data structs
	isPtr           bool                    // true when declared via spec.PtrStruct (emits Gen() homun.Gen[*T])
	hasExplicitName bool                    // true when spec.Name(...) was explicitly provided
	isConcreteInst  bool                    // true when targeting a concrete generic instantiation (e.g. Page[int])
}

// statefulTarget represents one stateful interface suite target declared via `spec.Stateful`.
type statefulTarget struct {
	stem        string
	obj         *types.TypeName
	typ         types.Type
	skipMethods map[string]bool
	customArgs  map[string]bool
	bundles     []bundlePoolSpec
}

type bundleSelectorSpec struct {
	method string
	param  string
	mixed  bool
}

type bundlePoolSpec struct {
	rawName      string
	exportedName string
	selectors    []bundleSelectorSpec
}

// effectiveFieldConstraint returns the effective FieldConstraint for field i of tgt.
func effectiveFieldConstraint(tgt *structTarget, i int) FieldConstraint {
	if fc, ok := tgt.constraints[i]; ok {
		return fc
	}
	return FieldConstraint{}
}

// hasNoCopyLock mirrors `go vet copylocks` (lockPath) plus sync/atomic structs (including
// atomic.Value, which must not be copied after first use): it reports whether value type t
// is or contains (through struct fields or arrays) a lock/no-copy value — specifically a type
// whose pointer receiver implements Lock()+Unlock() while its value receiver does not
// (covering sync.Mutex, sync.RWMutex, sync.Once, sync.WaitGroup, sync.Cond, atomic.Int64,
// atomic.Value, protoimpl.MessageState, and custom sync.noCopy types, without false positives
// on sync.Locker interfaces or value-receiver Lock/Unlock types).
//
// Cycle tracking uses the full instantiated type string as a DFS stack guard so distinct
// generic instantiations like Box[int] and Box[sync.Mutex] are both inspected.
func hasNoCopyLock(t types.Type, stack map[string]bool) (string, bool) {
	return hasNoCopyLockMemo(t, stack, nil, nil)
}

func hasNoCopyLockMemo(t types.Type, stack map[string]bool, lockCache map[types.Type]noCopyLockResult, ptrCache map[types.Type]bool) (string, bool) {
	if t == nil {
		return "", false
	}
	u := types.Unalias(t)
	if _, isIface := u.Underlying().(*types.Interface); isIface {
		return "", false
	}
	if _, isPtr := u.Underlying().(*types.Pointer); isPtr {
		return "", false
	}
	if lockCache != nil {
		if res, ok := lockCache[u]; ok {
			return res.reason, res.bad
		}
	}

	visitKey := types.TypeString(u, nil)
	if stack[visitKey] {
		return "", false
	}
	stack[visitKey] = true
	defer delete(stack, visitKey)

	if isSyncAtomicStruct(u) || hasPtrOnlyLockUnlockMemo(u, ptrCache) {
		reason := types.TypeString(u, nil)
		if lockCache != nil {
			lockCache[u] = noCopyLockResult{reason: reason, bad: true}
		}
		return reason, true
	}

	switch x := u.Underlying().(type) {
	case *types.Array:
		reason, bad := hasNoCopyLockMemo(x.Elem(), stack, lockCache, ptrCache)
		if lockCache != nil && (bad || len(stack) == 1) {
			lockCache[u] = noCopyLockResult{reason: reason, bad: bad}
		}
		return reason, bad
	case *types.Struct:
		for f := range x.Fields() {
			if reason, bad := hasNoCopyLockMemo(f.Type(), stack, lockCache, ptrCache); bad {
				out := fmt.Sprintf("field %s (%s)", f.Name(), reason)
				if lockCache != nil {
					lockCache[u] = noCopyLockResult{reason: out, bad: true}
				}
				return out, true
			}
		}
	}
	if lockCache != nil && len(stack) == 1 {
		lockCache[u] = noCopyLockResult{}
	}
	return "", false
}

func isSyncAtomicStruct(u types.Type) bool {
	named, ok := u.(*types.Named)
	if !ok || named.Obj() == nil || named.Obj().Pkg() == nil {
		return false
	}
	if _, isStruct := u.Underlying().(*types.Struct); !isStruct {
		return false
	}
	return named.Obj().Pkg().Path() == "sync/atomic"
}

// hasPtrOnlyLockUnlock reports whether *t implements Lock()+Unlock() (0 params, 0 results)
// while t itself does not — matching `go vet copylocks`.
func hasPtrOnlyLockUnlock(t types.Type) bool {
	return hasPtrOnlyLockUnlockMemo(t, nil)
}

func hasPtrOnlyLockUnlockMemo(t types.Type, cache map[types.Type]bool) bool {
	if _, isNamed := t.(*types.Named); !isNamed {
		return false
	}
	if cache != nil {
		if v, ok := cache[t]; ok {
			return v
		}
	}
	res := methodSetHasLocker(types.NewMethodSet(types.NewPointer(t))) &&
		!methodSetHasLocker(types.NewMethodSet(t))
	if cache != nil {
		cache[t] = res
	}
	return res
}

func methodSetHasLocker(ms *types.MethodSet) bool {
	hasLock := false
	hasUnlock := false
	for sel := range ms.Methods() {
		fn, ok := sel.Obj().(*types.Func)
		if !ok {
			continue
		}
		sig, ok := fn.Type().(*types.Signature)
		if !ok || sig.Params().Len() != 0 || sig.Results().Len() != 0 {
			continue
		}
		switch fn.Name() {
		case "Lock":
			hasLock = true
		case "Unlock":
			hasUnlock = true
		}
	}
	return hasLock && hasUnlock
}
