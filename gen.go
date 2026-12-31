package homun

import (
	"fmt"
	"math/rand/v2"

	"github.com/ironpark/homun/internal/tape"
)

const maxFilterAttempts = 64

func init() {
	tape.UnwrapSource = func(src any) *tape.Source {
		if s, ok := src.(*Source); ok && s != nil {
			return s.inner
		}
		return nil
	}
	tape.ReplayChoices = func(choices []uint64, expectedSchema uint64, limits tape.Limits, fn func(src any)) (ok bool) {
		rs := tape.NewExactReplaySource(choices, limits)
		hs := &Source{inner: rs}
		defer func() {
			if r := recover(); r != nil {
				switch r.(type) {
				case tape.OverrunSignal, tape.DiscardSignal, tape.SkipNowSignal:
					ok = false
					return
				default:
					panic(r)
				}
			}
		}()
		fn(hs)
		rs.CloseOpenSpans()
		return rs.ConsumedAllReplay() && tape.SchemaHash(rs.Choices(), rs.Spans()) == expectedSchema
	}
	tape.AttachHTMLTimelineWithMeta = func(t any, render func(title, replayToken, failure string) string) {
		if ht, ok := t.(*T); ok && ht != nil {
			ht.attachHTMLTimelineWithPriority(100, render)
		}
	}
	tape.AttachHTMLTimelineWithPriority = func(t any, priority int, render func(title, replayToken, failure string) string) {
		if ht, ok := t.(*T); ok && ht != nil {
			ht.attachHTMLTimelineWithPriority(priority, render)
		}
	}
	tape.AttachTraceSection = func(t any, key string, render func(title, replayToken, failure string) ([]byte, error)) {
		if ht, ok := t.(*T); ok && ht != nil {
			ht.attachTraceSection(key, render)
		}
	}
	tape.RecordStatefulMeta = func(t any, meta tape.StatefulRunMeta) {
		if ht, ok := t.(*T); ok && ht != nil {
			ht.recordStatefulMeta(meta)
		}
	}
	tape.RecordReplayStep = func(t any, step tape.ReplayStep) {
		if ht, ok := t.(*T); ok && ht != nil {
			ht.recordReplayStep(step)
		}
	}
}

// Source is the restricted primitive drawing interface passed to generators.
// Generators can only draw choices, repeat elements, and call Assume; test assertions
// (Fatalf, Cleanup, Label) are enforced at compile time to live on *homun.T only.
type Source struct {
	inner *tape.Source
}

// Draw draws a value from another generator inside Custom.
func (s *Source) Draw[V any](g Gen[V]) V {
	if g.draw == nil {
		panic("homun: nil generator passed to Source.Draw")
	}
	return g.draw(s)
}

// Assume discards the current run if cond is false.
func (s *Source) Assume(cond bool) {
	if !cond {
		panic(tape.DiscardSignal{Reason: "assumption failed in generator"})
	}
}

// DrawUint64 draws a normalized choice in [0, max] uniformly in Check mode (no size/edge bias).
func (s *Source) DrawUint64(max uint64) uint64 {
	return s.inner.Draw(max)
}

// DrawBiasedUint64 draws a choice in [0, max] with default edge & log-uniform biasing in Check mode.
func (s *Source) DrawBiasedUint64(max uint64, edgeProb float64) uint64 {
	return s.inner.DrawBiased(max, edgeProb)
}

// DrawBiasedEdges draws a choice in [0, max] using domain-specific edge ranks in Check mode.
// edgeProb and edges affect Check mode distribution only; decoding is identical across all modes.
func (s *Source) DrawBiasedEdges(max uint64, edgeProb float64, edges []uint64) uint64 {
	return s.inner.DrawBiasedEdges(max, edgeProb, edges)
}

// DrawUniformEdges draws a choice in [0, max] uniformly in Check mode with domain-specific edge ranks.
// edgeProb and edges affect Check mode distribution only; decoding is identical across all modes.
func (s *Source) DrawUniformEdges(max uint64, edgeProb float64, edges []uint64) uint64 {
	return s.inner.DrawUniformEdges(max, edgeProb, edges)
}

// DrawBool draws a boolean (0 -> false, 1 -> true). trueProb affects Check mode only.
func (s *Source) DrawBool(trueProb float64) bool {
	return s.inner.DrawBool(trueProb)
}

// DrawWeighted draws an index in [0, len(weights)-1].
// Weights are validated in all modes; weighting applies in Check mode only.
func (s *Source) DrawWeighted(weights []int) int {
	return s.inner.DrawWeighted(weights)
}

// Node executes fn inside a SpanNode structural frame tagged with tag.
// During shrinking, an outer SpanNode may be replaced directly by a strictly nested
// descendant SpanNode sharing the same tag (e.g., unwrapping recursive trees or JSON).
func (s *Source) Node(tag string, fn func()) {
	id := s.inner.BeginSpan(tape.SpanNode, tag)
	fn()
	s.inner.EndSpan(id)
}

// Repeat executes body between minLen and maxLen times using homun's unified shrinkable
// sequence frame, returning early if body returns false.
//
// Frame contract:
//   - Fixed length (minLen == maxLen): runs exactly minLen steps with no continue bits.
//   - Variable length (minLen < maxLen): every step uses a uniform [continueBit, body]
//     SpanElement frame. For i < minLen, the continue bit is read and ignored (always continues)
//     so all-zero tapes produce valid minLen-element values without discarding, while preserving
//     zero-desync deletion of any element (including index 0) when len > minLen.
//   - Upon reaching maxLen (when minLen < maxLen), a stop marker Draw(0) is always emitted so
//     deleting any element from a maxLen sequence leaves a valid stop bit without desync.
func (s *Source) Repeat(minLen, maxLen int, body func(i int) bool) {
	if minLen < 0 || maxLen < minLen {
		panic(fmt.Sprintf("homun: Repeat invalid length range [%d, %d]", minLen, maxLen))
	}
	if minLen == maxLen {
		for i := range minLen {
			s.inner.ChargeStep()
			if !body(i) {
				return
			}
		}
		return
	}

	maxExtra := maxLen - minLen
	repID := s.inner.BeginRepeat(minLen, maxLen)
	_ = s.inner.EnterRepeat()
	defer s.inner.ExitRepeat()
	for i := range maxLen {
		// In strict ModeReplay, a failure recorded mid-Repeat stops before emitting a trailing
		// stop bit. Once the bug is fixed, stopping cleanly at the exact step boundary allows
		// strict Replay to validate the full schema and pass, while mid-step truncation still
		// triggers OverrunSignal inside body.
		if i >= minLen && s.inner.ConsumeReplayBoundary() {
			return
		}
		s.inner.ChargeStep()
		elemStart := s.inner.ChoiceLen()
		spanID := s.inner.BeginSpan(tape.SpanElement, "")
		if i < minLen {
			// Read bit to keep frame uniform across all indices, but ignore its value
			// so minLen required elements never discard on all-zero / random fuzz tapes.
			_ = s.inner.DrawBool(1.0)
		} else {
			if !s.inner.DrawContinue(maxExtra) {
				s.inner.CancelSpan(spanID)
				s.inner.RecordRepeatOptionalStop(repID, elemStart)
				return
			}
		}
		cont := body(i)
		s.inner.EndSpan(spanID)
		s.inner.RecordRepeatElem(repID, elemStart, s.inner.ChoiceLen())
		if !cont {
			return
		}
	}
	// Always emit trailing stop marker at maxLen, unless strict ModeReplay hit a clean
	// EOF boundary from a failure recorded inside the final element (i == maxLen - 1).
	if s.inner.ConsumeReplayBoundary() {
		return
	}
	_ = s.inner.Draw(0)
}

// Gen[T] is a concrete generic generator type.
//
// Go 1.27 API rule:
//   - Transformations (Map, FlatMap, Filter) are methods on Gen[T].
//   - Constructors/combinators (SliceOf, PtrOrNil, OneOf, etc.) are free functions in homun/gen.
type Gen[T any] struct {
	draw func(s *Source) T
}

// IsZero reports whether g is the zero-value Gen (uninitialized, with no draw function).
func (g Gen[T]) IsZero() bool {
	return g.draw == nil
}

// Custom defines a generator backed by imperative Source.Draw, Source.Repeat, and Source.Assume calls.
// Inside fn, draw from child generators with s.Draw(childGen) (not t.Draw):
//
//	pairGen := homun.Custom(func(s *homun.Source) Pair {
//		return Pair{
//			A: s.Draw(gen.IntRange(0, 100)),
//			B: s.Draw(gen.String(0, 16)),
//		}
//	})
func Custom[T any](fn func(s *Source) T) Gen[T] {
	if fn == nil {
		panic("homun: Custom requires a non-nil function")
	}
	return Gen[T]{draw: fn}
}

// Map transforms values produced by g into type U while preserving unified Choice-Tape shrinking.
func (g Gen[T]) Map[U any](fn func(T) U) Gen[U] {
	if g.IsZero() {
		panic("homun: Map called on zero-value Gen")
	}
	if fn == nil {
		panic("homun: Map requires a non-nil function")
	}
	return Gen[U]{
		draw: func(s *Source) U {
			return fn(g.draw(s))
		},
	}
}

// FlatMap chains a dependent generator whose output depends on the value drawn from g.
func (g Gen[T]) FlatMap[U any](fn func(T) Gen[U]) Gen[U] {
	if g.IsZero() {
		panic("homun: FlatMap called on zero-value Gen")
	}
	if fn == nil {
		panic("homun: FlatMap requires a non-nil function")
	}
	return Gen[U]{
		draw: func(s *Source) U {
			next := fn(g.draw(s))
			if next.IsZero() {
				panic("homun: FlatMap callback returned zero-value Gen")
			}
			return next.draw(s)
		},
	}
}

// Filter resamples from g until pred(v) returns true, up to a bounded retry cap.
// If the retry cap is exceeded (e.g., on an all-zero tape rejecting 0), the run is discarded.
func (g Gen[T]) Filter(pred func(T) bool) Gen[T] {
	if g.IsZero() {
		panic("homun: Filter called on zero-value Gen")
	}
	if pred == nil {
		panic("homun: Filter requires a non-nil predicate")
	}
	return Gen[T]{
		draw: func(s *Source) T {
			for range maxFilterAttempts {
				v := g.draw(s)
				if pred(v) {
					return v
				}
			}
			panic(tape.DiscardSignal{Reason: "filter retry limit exceeded"})
		},
	}
}

// Example generates a single deterministic sample value for inspection or debugging,
// retrying with derived seeds if an assumption/filter discards.
func (g Gen[T]) Example(seed ...uint64) T {
	if g.IsZero() {
		panic("homun: Example called on zero-value Gen")
	}
	var base uint64 = 1
	if len(seed) > 0 {
		base = seed[0]
	}
	for attempt := range uint64(64) {
		s := base + attempt
		rng := rand.New(rand.NewPCG(s, s^0x9e3779b97f4a7c15))
		src := &Source{inner: tape.NewCheckSource(rng, 0.5, tape.Limits{})}
		var (
			val       T
			discarded bool
		)
		func() {
			defer func() {
				if r := recover(); r != nil {
					if _, ok := r.(tape.DiscardSignal); ok {
						discarded = true
						return
					}
					panic(r)
				}
			}()
			val = g.draw(src)
		}()
		if !discarded {
			return val
		}
	}
	panic("homun: Example gave up after 64 discarded attempts")
}
