package homun

import "testing"

// CheckWithFixture runs prop repeatedly using the full Check pipeline (replay override,
// regression corpus, local cache, shrinking, stats, WithWorkers, WithMaxFailures, WithSwarm,
// WithCoverageGuided, WithStrictCoverage, WithPropID) while managing a per-worker fixture
// lifecycle.
//
// Lifecycle guarantees:
//   - Under sequential execution (default single worker, HOMUN_REPLAY, regression corpus,
//     local cache, shrinking, or targeting handoff): setup is called lazily at most once on
//     the first sequential evaluation and its returned cleanup (if non-nil) runs via defer
//     when CheckWithFixture exits (including on failure/shrinking).
//   - Under parallel execution (WithWorkers(n > 1)): each worker goroutine invokes setup(t)
//     once before entering the work loop to obtain its own private fixture F, reuses it across
//     all attempts on that worker, and invokes its returned cleanup (if non-nil) via defer
//     when the worker exits.
//
// Panics immediately if t, setup, or prop is nil.
func CheckWithFixture[F any](
	t *testing.T,
	setup func(t testing.TB) (F, func()),
	prop func(t *T, fixture F),
	opts ...Option,
) {
	if t == nil {
		panic("homun.CheckWithFixture: t must not be nil")
	}
	if setup == nil {
		panic("homun.CheckWithFixture: setup must not be nil")
	}
	if prop == nil {
		panic("homun.CheckWithFixture: prop must not be nil")
	}
	t.Helper()

	var (
		seqInit    bool
		seqFixture F
		seqCleanup func()
	)
	defer func() {
		if seqCleanup != nil {
			seqCleanup()
		}
	}()

	seqProp := func(ht *T) {
		if !seqInit {
			seqFixture, seqCleanup = setup(t)
			seqInit = true
		}
		prop(ht, seqFixture)
	}
	workerFactory := func() (func(*T), func()) {
		fix, cleanup := setup(t)
		return func(ht *T) {
			prop(ht, fix)
		}, cleanup
	}

	checkWithFactory(t, seqProp, workerFactory, opts...)
}

// RunWithFixture executes a property check with a per-worker fixture lifecycle without a
// *testing.T and returns structured results. Like Run, it is strictly deterministic from
// opts alone and does not read HOMUN_* environment variables or the local failure cache.
//
// Panics immediately if setup or prop is nil.
func RunWithFixture[F any](
	propName string,
	setup func() (F, func()),
	prop func(t *T, fixture F),
	opts ...Option,
) Result {
	if setup == nil {
		panic("homun.RunWithFixture: setup must not be nil")
	}
	if prop == nil {
		panic("homun.RunWithFixture: prop must not be nil")
	}

	var (
		seqInit    bool
		seqFixture F
		seqCleanup func()
	)
	defer func() {
		if seqCleanup != nil {
			seqCleanup()
		}
	}()

	seqProp := func(ht *T) {
		if !seqInit {
			seqFixture, seqCleanup = setup()
			seqInit = true
		}
		prop(ht, seqFixture)
	}
	workerFactory := func() (func(*T), func()) {
		fix, cleanup := setup()
		return func(ht *T) {
			prop(ht, fix)
		}, cleanup
	}

	return runWithFactory(propName, seqProp, workerFactory, opts...)
}
