package kvexample_test

import (
	"fmt"
	"hash/fnv"
	"maps"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/homun"
	kvexample "github.com/ironpark/homun/examples/stateful"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

// Reference model for KVStore.
type kvModel struct {
	data map[string]int
}

func newKVModel() kvModel { return kvModel{data: make(map[string]int)} }

func cloneKVModel(m kvModel) kvModel {
	return kvModel{data: maps.Clone(m.data)}
}

func equalKVModel(a, b kvModel) bool {
	return maps.Equal(a.data, b.data)
}

func hashKVModel(m kvModel) uint64 {
	h := fnv.New64a()
	keys := slices.Sorted(maps.Keys(m.data))
	for _, k := range keys {
		fmt.Fprintf(h, "%s=%d;", k, m.data[k])
	}
	return h.Sum64()
}

// Actions implement stateful.Action[*kvexample.KVStore, kvModel].
// The exact same actions drive both sequential stateful.Run and concurrent stateful.RunParallel.

type putAction struct {
	stateful.AlwaysPre[kvModel]
	key string
	val int
}

func (a putAction) String() string { return fmt.Sprintf("Put(%q, %d)", a.key, a.val) }
func (a putAction) Invoke(sut *kvexample.KVStore) stateful.Observation[kvModel] {
	sut.Put(a.key, a.val)
	return stateful.Observe(a.String(), func(m *kvModel) error {
		m.data[a.key] = a.val
		return nil
	})
}

type getAction struct {
	stateful.AlwaysPre[kvModel]
	key string
}

func (a getAction) String() string { return fmt.Sprintf("Get(%q)", a.key) }
func (a getAction) Invoke(sut *kvexample.KVStore) stateful.Observation[kvModel] {
	gotVal, gotOK := sut.Get(a.key)
	desc := fmt.Sprintf("Get(%q) -> (%d, %v)", a.key, gotVal, gotOK)
	return stateful.Observe(desc, func(m *kvModel) error {
		wantVal, wantOK := m.data[a.key]
		if gotOK != wantOK || gotVal != wantVal {
			return fmt.Errorf("got (%d, %v), want (%d, %v)", gotVal, gotOK, wantVal, wantOK)
		}
		return nil
	})
}

type deleteAction struct {
	stateful.AlwaysPre[kvModel]
	key string
}

func (a deleteAction) String() string { return fmt.Sprintf("Delete(%q)", a.key) }
func (a deleteAction) Invoke(sut *kvexample.KVStore) stateful.Observation[kvModel] {
	sut.Delete(a.key)
	return stateful.Observe(a.String(), func(m *kvModel) error {
		delete(m.data, a.key)
		return nil
	})
}

func kvActions() []stateful.ActionSpec[*kvexample.KVStore, kvModel] {
	keyGen := gen.OneOf("a", "b", "c")
	valGen := gen.IntRange(0, 10)
	return []stateful.ActionSpec[*kvexample.KVStore, kvModel]{
		stateful.StaticSpec[*kvexample.KVStore, kvModel]("Put", 3, homun.Custom(func(s *homun.Source) putAction {
			return putAction{key: s.Draw(keyGen), val: s.Draw(valGen)}
		})),
		stateful.StaticSpec[*kvexample.KVStore, kvModel]("Get", 2, keyGen.Map(func(k string) getAction {
			return getAction{key: k}
		})),
		stateful.StaticSpec[*kvexample.KVStore, kvModel]("Delete", 1, keyGen.Map(func(k string) deleteAction {
			return deleteAction{key: k}
		})),
	}
}

func kvBaseConfig() stateful.Config[*kvexample.KVStore, kvModel] {
	return stateful.Config[*kvexample.KVStore, kvModel]{
		MaxSteps: 30,
		NewSUT:   kvexample.NewKVStore,
		NewModel: newKVModel,
		Actions:  kvActions(),
		CheckInvariant: func(sut *kvexample.KVStore, m kvModel) error {
			snap := sut.Snapshot()
			if !maps.Equal(snap, m.data) {
				return fmt.Errorf("snapshot %v != model %v", snap, m.data)
			}
			return nil
		},
	}
}

// TestKVStoreSequential runs sequential model-based testing via stateful.Run.
func TestKVStoreSequential(t *testing.T) {
	stateful.Run(t, kvBaseConfig(), homun.WithChecks(50))
}

// TestKVStoreParallelLinearizable runs concurrent linearizability verification
// reusing the exact same Action/Observation specification, using FinalSnapshot
// for a single quiescent final-state capture and AttemptTimeout for deadlock safety.
func TestKVStoreParallelLinearizable(t *testing.T) {
	base := kvBaseConfig()
	base.CheckInvariant = nil // use FinalSnapshot for 1-shot quiescent parallel verification
	stateful.RunParallel(t, stateful.ParallelConfig[*kvexample.KVStore, kvModel]{
		Config:           base,
		Workers:          3,
		MaxPrefixSteps:   3,
		MaxParallelSteps: 4,
		ParallelRetries:  5,
		AttemptTimeout:   2 * time.Second,
		CloneModel:       cloneKVModel,
		EqualModel:       equalKVModel,
		HashModel:        hashKVModel,
		FinalSnapshot: func(sut *kvexample.KVStore) func(kvModel) error {
			snap := sut.Snapshot()
			return func(finalM kvModel) error {
				if !maps.Equal(snap, finalM.data) {
					return fmt.Errorf("final snapshot %v != model %v", snap, finalM.data)
				}
				return nil
			}
		},
	}, homun.WithChecks(25), homun.WithNoCache())
}

// TestKVStoreSyncTestVirtualTTL demonstrates UseSyncTest: Go 1.27 testing/synctest
// virtualizes time.Sleep(2*time.Hour) so TTL expiration finishes instantaneously.
func TestKVStoreSyncTestVirtualTTL(t *testing.T) {
	var seq uint64
	var mu sync.Mutex
	nextKey := func() string {
		mu.Lock()
		defer mu.Unlock()
		seq++
		return fmt.Sprintf("ttl-%d", seq)
	}

	var actions []stateful.ActionSpec[*kvexample.KVStore, kvModel]
	actions = append(actions, kvActions()...)
	actions = append(actions, stateful.StaticSpec[*kvexample.KVStore, kvModel]("PutExpiredTTL", 1,
		gen.IntRange(1, 5).Map(func(v int) ttlAction {
			return ttlAction{nextKey: nextKey, val: v}
		}),
	))

	stateful.RunParallel(t, stateful.ParallelConfig[*kvexample.KVStore, kvModel]{
		NewSUT:           kvexample.NewKVStore,
		NewModel:         newKVModel,
		Actions:          actions,
		Workers:          2,
		MaxPrefixSteps:   1,
		MaxParallelSteps: 3,
		ParallelRetries:  2,
		CloneModel:       cloneKVModel,
		EqualModel:       equalKVModel,
		HashModel:        hashKVModel,
		UseSyncTest:      true,
	}, homun.WithChecks(15), homun.WithNoCache())
}

type ttlAction struct {
	stateful.AlwaysPre[kvModel]
	nextKey func() string
	val     int
}

func (a ttlAction) String() string { return fmt.Sprintf("PutTTL+Expire(%d)", a.val) }
func (a ttlAction) Invoke(sut *kvexample.KVStore) stateful.Observation[kvModel] {
	// Virtual time inside testing/synctest advances 2 hours in microseconds.
	key := a.nextKey()
	sut.PutWithTTL(key, a.val, time.Hour)
	time.Sleep(2 * time.Hour)
	_, ok := sut.Get(key)
	desc := fmt.Sprintf("PutTTL+Expire(%q) -> present=%v", key, ok)
	return stateful.Observe(desc, func(m *kvModel) error {
		if ok {
			return fmt.Errorf("expected key %q to expire after 2h", key)
		}
		return nil
	})
}

type buggyCounter struct {
	mu sync.Mutex
	n  int
}

func (c *buggyCounter) Inc() int {
	c.mu.Lock()
	v := c.n
	c.mu.Unlock()
	runtime.Gosched() // widen read-modify-write race window
	c.mu.Lock()
	c.n = v + 1
	out := c.n
	c.mu.Unlock()
	return out
}

type incAction struct {
	stateful.AlwaysPre[int]
}

func (incAction) String() string { return "Inc()" }
func (incAction) Invoke(c *buggyCounter) stateful.Observation[int] {
	got := c.Inc()
	return stateful.Observe(fmt.Sprintf("Inc() -> %d", got), func(m *int) error {
		*m++
		if got != *m {
			return fmt.Errorf("got %d, want %d", got, *m)
		}
		return nil
	})
}

// TestParallelCatchesLostUpdate demonstrates homun finding a real non-linearizable
// lost-update race on a buggy counter and shrinking it to minimal concurrent calls.
func TestParallelCatchesLostUpdate(t *testing.T) {
	res := homun.Run("buggy_counter_linearizability", stateful.ParallelProperty(stateful.ParallelConfig[*buggyCounter, int]{
		NewSUT:   func() *buggyCounter { return &buggyCounter{} },
		NewModel: func() int { return 0 },
		Actions: []stateful.ActionSpec[*buggyCounter, int]{
			stateful.StaticSpec[*buggyCounter, int]("Inc", 1, gen.Const(incAction{})),
		},
		Workers:          2,
		MaxPrefixSteps:   0,
		MaxParallelSteps: 4,
		ParallelRetries:  10,
		ShrinkRetries:    30,
		CloneModel:       func(m int) int { return m },
		EqualModel:       func(a, b int) bool { return a == b },
		HashModel:        func(m int) uint64 { return uint64(m) },
	}), homun.WithSeed(7), homun.WithChecks(20))

	if res.Passed {
		t.Fatal("expected linearizability violation on buggy counter")
	}
}
