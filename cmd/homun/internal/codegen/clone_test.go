package codegen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/homun/cmd/homun/internal/codegen"
)

func TestStatefulLockAndNoCopyPrecision(t *testing.T) {
	t.Parallel()

	t.Run("value_receiver_and_parameterized_lock_accepted", func(t *testing.T) {
		t.Parallel()
		dir := setupTempFixtureModule(t, map[string]string{
			"lockable.go": `package lockable

import "context"

// ValLocker has value-receiver Lock()/Unlock(), which is copyable per go vet copylocks.
type ValLocker struct{ N int }

func (ValLocker) Lock()   {}
func (ValLocker) Unlock() {}

// ParamLocker has parameterized Lock/Unlock methods (not sync.Locker / noCopy).
type ParamLocker struct{ N int }

func (*ParamLocker) Lock(ctx context.Context) error   { return nil }
func (*ParamLocker) Unlock(ctx context.Context) error { return nil }

// PtrLocker is a true pointer-only 0-arg Lock()/Unlock() noCopy struct.
type PtrLocker struct{ N int }

func (*PtrLocker) Lock()   {}
func (*PtrLocker) Unlock() {}

type Service[K comparable] interface {
	UseVal(v ValLocker) int
	UseParam(p ParamLocker) int
	UseGeneric(k K)
}
`,
			"lockable_test.go": `package lockable

import "github.com/ironpark/homun/spec"

func _(v *ValLocker)             { spec.Struct(v) }
func _(p *ParamLocker)           { spec.Struct(p) }
func _[K comparable](s Service[K]) { spec.Stateful(s) }
`,
		})
		_, genBytes, err := codegen.Run(codegen.Options{Dir: dir})
		if err != nil {
			t.Fatalf("expected value-receiver and parameterized Lock/Unlock structs to be accepted, got error: %v", err)
		}
		genSrc := string(genBytes)
		if !strings.Contains(genSrc, "func homunIsMutableReflectType_Service(") {
			t.Fatalf("expected emitted homunIsMutableReflectType_Service helper in generated file")
		}
		checkTest := `package lockable

import (
	"reflect"
	"sync"
	"testing"
)

func TestReflectHelperNoCopyPrecision(t *testing.T) {
	if homunIsMutableReflectType_Service(reflect.TypeFor[ValLocker](), map[reflect.Type]bool{}) {
		t.Fatal("ValLocker (value-receiver Lock/Unlock) should not be treated as mutable/noCopy")
	}
	if homunIsMutableReflectType_Service(reflect.TypeFor[ParamLocker](), map[reflect.Type]bool{}) {
		t.Fatal("ParamLocker (parameterized Lock/Unlock) should not be treated as mutable/noCopy")
	}
	if !homunIsMutableReflectType_Service(reflect.TypeFor[PtrLocker](), map[reflect.Type]bool{}) {
		t.Fatal("PtrLocker (pointer-only 0-arg Lock/Unlock) must be treated as mutable/noCopy")
	}
	if !homunIsMutableReflectType_Service(reflect.TypeFor[sync.Mutex](), map[reflect.Type]bool{}) {
		t.Fatal("sync.Mutex must be treated as mutable/noCopy")
	}
	if !homunIsMutableReflectType_Service(reflect.TypeFor[sync.Locker](), map[reflect.Type]bool{}) {
		t.Fatal("sync.Locker interface must still be treated as mutable")
	}
}
`
		if err := os.WriteFile(filepath.Join(dir, "helper_check_test.go"), []byte(checkTest), 0o644); err != nil {
			t.Fatal(err)
		}
		runGo(t, dir, "test", "-count=1", "-run", "TestReflectHelperNoCopyPrecision", ".")
	})

	t.Run("external_unexported_nonembedded_mutex_rejected", func(t *testing.T) {
		t.Parallel()
		dir := setupTempFixtureModule(t, map[string]string{
			"svc.go": `package svc

import "example.com/fixture/extpkg"

type Service interface {
	Get() extpkg.Holder
}
`,
			"svc_test.go": `package svc

import "github.com/ironpark/homun/spec"

func _(s Service) { spec.Stateful(s) }
`,
		})
		extDir := filepath.Join(dir, "extpkg")
		if err := os.MkdirAll(extDir, 0o755); err != nil {
			t.Fatal(err)
		}
		extSrc := `package extpkg

import "sync"

type hidden struct {
	mu sync.Mutex
}

type Holder struct {
	inner hidden
	Name  string
}
`
		if err := os.WriteFile(filepath.Join(extDir, "extpkg.go"), []byte(extSrc), 0o644); err != nil {
			t.Fatal(err)
		}
		_, _, err := codegen.Run(codegen.Options{Dir: dir})
		if err == nil {
			t.Fatal("expected error for external struct with unexported non-embedded struct field containing sync.Mutex")
		}
		if !strings.Contains(err.Error(), "non-copyable lock/sync value") {
			t.Fatalf("expected non-copyable lock/sync value error, got: %v", err)
		}
	})
}

func TestStatefulGenericMapPreservesPointerKeyIdentity(t *testing.T) {
	t.Parallel()
	dir := setupTempFixtureModule(t, map[string]string{
		"store.go": `package store

type Store[K comparable, V any] interface {
	Put(k K, v V)
	Snapshot() map[K]V
}
`,
		"store_test.go": `package store

import "github.com/ironpark/homun/spec"

func _[K comparable, V any](s Store[K, V]) { spec.Stateful(s) }
`,
	})
	_, genBytes, err := codegen.Run(codegen.Options{Dir: dir})
	if err != nil {
		t.Fatalf("codegen.Run failed: %v", err)
	}
	genSrc := string(genBytes)
	if !strings.Contains(genSrc, "func(src0 map[K]V) map[K]V") {
		t.Fatalf("expected map[K]V snapshot clone helper in generated file")
	}
	if strings.Contains(genSrc, "dst0[func(src1 K)") {
		t.Fatalf("expected generic map[K]V clone to preserve key identity without invoking cloneK:\n%s", genSrc)
	}

	verifyTest := `package store

import (
	"fmt"
	"testing"
)

type memStore struct {
	m map[*int]int
}

func (s *memStore) Put(k *int, v int)      { s.m[k] = v }
func (s *memStore) Snapshot() map[*int]int { return s.m }

type storeModelSpy struct {
	wantKey *int
}

func (m *storeModelSpy) InitSUT() Store[*int, int] { return nil }
func (m *storeModelSpy) InitModel() struct{}       { return struct{}{} }
func (m *storeModelSpy) ModelPut(st *struct{}, args StorePutArgs[*int, int]) error {
	return nil
}
func (m *storeModelSpy) ModelSnapshot(st *struct{}, got map[*int]int) error {
	if _, ok := got[m.wantKey]; !ok {
		return fmt.Errorf("missing original pointer key %p in snapshot map %v", m.wantKey, got)
	}
	return nil
}

func TestGenericMapKeyIdentityRuntime(t *testing.T) {
	key := new(int)
	*key = 42
	s := &memStore{m: map[*int]int{key: 7}}
	cloneCalls := 0
	act := StoreSnapshotAction[*int, int, struct{}]{
		spec: &storeModelSpy{wantKey: key},
		cloneK: func(k *int) *int {
			cloneCalls++
			cp := *k
			return &cp
		},
	}
	obs := act.Invoke(s)
	var st struct{}
	if err := obs.Step(&st); err != nil {
		t.Fatalf("expected snapshot map to preserve pointer key identity, got: %v", err)
	}
	if cloneCalls != 0 {
		t.Fatalf("expected cloneK not to be called for map[K]V key, got %d calls", cloneCalls)
	}
}
`
	if err := os.WriteFile(filepath.Join(dir, "map_key_identity_test.go"), []byte(verifyTest), 0o644); err != nil {
		t.Fatal(err)
	}
	runGo(t, dir, "test", "-count=1", "-run", "TestGenericMapKeyIdentityRuntime", ".")
}
