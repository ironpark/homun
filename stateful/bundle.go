package stateful

import (
	"fmt"
	"math"
	"slices"

	"github.com/ironpark/homun"
)

// Bundle is an ordered, deduplicated, copy-on-write dynamic resource pool designed to be
// embedded directly inside a stateful reference model M (Hypothesis RuleBasedStateMachine style).
//
// Embed Bundle[T] in your model struct (e.g. `Users stateful.Bundle[string]`), populate it
// inside Observation.Step via Add / Remove, and draw live handles in subsequent actions via
// Bundle.Gen, Bundle.GenOr, or BundleSpec.
//
// Value & parallel safety:
//   - Add and Remove are copy-on-write, so shallow struct copies of a model never alias or
//     corrupt another branch's slice backing array (Clone is still provided for explicit copying).
//   - If T is a pointer or contains mutable references, copying the Bundle shares the pointees;
//     treat handle values stored in Bundle as immutable identifiers.
//   - Handles must satisfy reflexive equality (v == v); Add panics on non-reflexive values like NaN.
type Bundle[T comparable] struct {
	items []T
}

// Add inserts v into the bundle if it is not already present, preserving insertion order.
// Panics if v != v (non-reflexive values such as float NaN).
func (b *Bundle[T]) Add(v T) {
	if v != v {
		panic("stateful.Bundle.Add: value is not reflexive (e.g. NaN); Bundle requires reflexive equality")
	}
	if slices.Contains(b.items, v) {
		return
	}
	next := make([]T, len(b.items)+1)
	copy(next, b.items)
	next[len(b.items)] = v
	b.items = next
}

// Remove deletes v from the bundle if present, preserving the order of remaining items.
// Reports whether v was found and removed.
func (b *Bundle[T]) Remove(v T) bool {
	idx := slices.Index(b.items, v)
	if idx < 0 {
		return false
	}
	if len(b.items) == 1 {
		b.items = nil
		return true
	}
	next := make([]T, len(b.items)-1)
	copy(next, b.items[:idx])
	copy(next[idx:], b.items[idx+1:])
	b.items = next
	return true
}

// Contains reports whether v is currently in the bundle.
func (b Bundle[T]) Contains(v T) bool {
	return slices.Contains(b.items, v)
}

// Len returns the number of live handles in the bundle.
func (b Bundle[T]) Len() int {
	return len(b.items)
}

// Empty reports whether the bundle contains no handles.
func (b Bundle[T]) Empty() bool {
	return len(b.items) == 0
}

// Items returns a defensive copy of all handles currently in the bundle in insertion order.
func (b Bundle[T]) Items() []T {
	return slices.Clone(b.items)
}

// Clone returns an independent deep copy of the bundle's backing slice for CloneModel.
func (b Bundle[T]) Clone() Bundle[T] {
	return Bundle[T]{items: slices.Clone(b.items)}
}

// Equal reports whether b and other contain the exact same handles in the same insertion order.
// Note: Equal is intentionally order-sensitive (matching ordinal index generation); in parallel
// linearizer memoization, two branches that added the same handles in different orders are
// treated as distinct model states.
func (b Bundle[T]) Equal(other Bundle[T]) bool {
	return slices.Equal(b.items, other.items)
}

// Hash writes len(b) and each handle in insertion order into h, matching Bundle.Equal's
// order-sensitive equality semantics for ParallelConfig.HashModel.
func (b Bundle[T]) Hash(h *ModelHasher, writeItem func(*ModelHasher, T)) {
	if h == nil {
		panic("stateful.Bundle.Hash: hasher must not be nil")
	}
	if writeItem == nil {
		panic("stateful.Bundle.Hash: writeItem must not be nil")
	}
	h.WriteUint64(uint64(len(b.items)))
	for _, item := range b.items {
		writeItem(h, item)
	}
}

// Gen returns a Choice-Tape generator that picks an existing handle by ordinal index
// (choice in [0, b.Len()-1]). If b is empty, Gen consumes a single zero-max choice and
// returns the zero value of T so choice alignment stays stable across step deletions;
// pair with a Pre guard (`!m.Pool.Empty()`) or use BundleSpec.
//
// Because Gen records the ordinal index rather than the concrete handle value, strict Replay
// remains deterministic even when the SUT allocates fresh random IDs on each run.
func (b Bundle[T]) Gen() homun.Gen[T] {
	// b.items is copy-on-write immutable (Add/Remove always allocate a fresh slice).
	items := b.items
	return homun.Custom(func(s *homun.Source) T {
		if len(items) == 0 {
			_ = s.DrawUint64(0)
			var zero T
			return zero
		}
		idx := s.DrawUint64(uint64(len(items) - 1))
		return items[idx]
	})
}

// GenOr returns a generator that draws an existing handle from b with probability pickProb
// in Check mode when b is non-empty, and otherwise draws from fallback (useful for testing
// both existing and non-existent handles in Get/Delete actions).
// Choice 0 always selects fallback so all-zero tapes terminate cleanly.
func (b Bundle[T]) GenOr(pickProb float64, fallback homun.Gen[T]) homun.Gen[T] {
	if math.IsNaN(pickProb) || pickProb < 0 || pickProb > 1 {
		panic(fmt.Sprintf("stateful.Bundle.GenOr: pickProb (%g) must be in [0, 1]", pickProb))
	}
	if fallback.IsZero() {
		panic("stateful.Bundle.GenOr: fallback must not be zero-value Gen")
	}
	// b.items is copy-on-write immutable (Add/Remove always allocate a fresh slice).
	items := b.items
	return homun.Custom(func(s *homun.Source) T {
		if len(items) == 0 {
			_ = s.DrawUint64(0)
			return s.Draw(fallback)
		}
		if s.DrawBool(pickProb) {
			idx := s.DrawUint64(uint64(len(items) - 1))
			return items[idx]
		}
		return s.Draw(fallback)
	})
}

type bundleAction[S any, M any, T comparable, A Action[S, M]] struct {
	extract func(m M) Bundle[T]
	handle  T
	inner   A
	hasItem bool
}

func (a bundleAction[S, M, T, A]) String() string {
	if !a.hasItem {
		return "<empty bundle>"
	}
	return a.inner.String()
}

func (a bundleAction[S, M, T, A]) Pre(m M) bool {
	if !a.hasItem {
		return false
	}
	if !a.extract(m).Contains(a.handle) {
		return false
	}
	return a.inner.Pre(m)
}

func (a bundleAction[S, M, T, A]) Invoke(sut S) Observation[M] {
	return a.inner.Invoke(sut)
}

// BundleSpec constructs an ActionSpec that draws a live handle from extract(m), builds a
// concrete Action A via build(handle, m), and automatically gates Pre on bundle membership
// (`extract(m).Contains(handle) && action.Pre(m)`).
//
// When extract(m) is empty, build is NOT called (a single zero-max choice is consumed and
// Pre returns false), eliminating empty-pool boilerplate and nil-handle panics.
//
// Parallel note: under RunParallel, Pre gates step planning against the post-prefix model
// (and is re-bound against each retry's fresh post-prefix model), whereas concurrent worker
// steps are NOT re-gated by Pre inside the linearizer DFS. Actions driven by BundleSpec in
// RunParallel must therefore be total operations (handling concurrent deletion gracefully via
// their Observation rather than panicking).
func BundleSpec[S any, M any, T comparable, A Action[S, M]](
	name string,
	weight int,
	extract func(m M) Bundle[T],
	build func(handle T, m M) homun.Gen[A],
) ActionSpec[S, M] {
	if extract == nil {
		panic(fmt.Sprintf("stateful.BundleSpec(%q): extract function must not be nil", name))
	}
	if build == nil {
		panic(fmt.Sprintf("stateful.BundleSpec(%q): build function must not be nil", name))
	}
	return ActionSpec[S, M]{
		Name:   name,
		Weight: weight,
		Gen: func(m M) homun.Gen[Action[S, M]] {
			b := extract(m)
			items := b.Items()
			return homun.Custom(func(s *homun.Source) Action[S, M] {
				if len(items) == 0 {
					_ = s.DrawUint64(0)
					return bundleAction[S, M, T, A]{extract: extract, hasItem: false}
				}
				idx := s.DrawUint64(uint64(len(items) - 1))
				handle := items[idx]
				inner := s.Draw(build(handle, m))
				return bundleAction[S, M, T, A]{
					extract: extract,
					handle:  handle,
					inner:   inner,
					hasItem: true,
				}
			})
		},
	}
}
