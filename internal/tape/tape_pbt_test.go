package tape_test

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/internal/tape"
)

func genChoiceMax() homun.Gen[uint64] {
	return gen.OneOfGen(
		gen.OneOf[uint64](0, 1, 2, 7, 15, 127, 128, 255, 16383, 16384, math.MaxUint32, math.MaxUint64-1, math.MaxUint64),
		gen.UintRange[uint64](0, 1000),
		gen.Uint64(),
	)
}

func genChoice() homun.Gen[tape.Choice] {
	return homun.Custom(func(s *homun.Source) tape.Choice {
		maxVal := s.Draw(genChoiceMax())
		var val uint64
		if maxVal > 0 {
			switch s.Draw(gen.IntRange(0, 4)) {
			case 0:
				val = 0
			case 1:
				val = maxVal
			case 2:
				val = min(uint64(127), maxVal)
			case 3:
				val = min(uint64(128), maxVal)
			default:
				val = s.Draw(gen.UintRange[uint64](0, maxVal))
			}
		}
		return tape.Choice{Value: val, Max: maxVal}
	})
}

func genSpan() homun.Gen[tape.Span] {
	return homun.Custom(func(s *homun.Source) tape.Span {
		start := s.Draw(gen.IntRange(0, 64))
		end := s.Draw(gen.IntRange(start, 64))
		parent := s.Draw(gen.IntRange(-1, 16))
		kind := tape.SpanKind(s.Draw(gen.IntRange(0, 2)))
		label := s.Draw(gen.StringN(0, 16))
		return tape.Span{
			Start:  start,
			End:    end,
			Parent: parent,
			Kind:   kind,
			Label:  label,
		}
	})
}

func TestCodecEncodeDecodeRoundtripAndMutationPBT(t *testing.T) {
	t.Run("roundtrip_boundaries_and_structured_mutations", func(t *testing.T) {
		homun.Check(t, func(t *homun.T) {
			propName := t.Draw("propName", gen.OneOfGen(
				gen.StringN(0, 32),
				gen.StringUTF8Edge(0, 16),
			))
			choices := t.Draw("choices", gen.SliceOf(genChoice(), 0, 32))
			spans := t.Draw("spans", gen.SliceOf(genSpan(), 0, 16))

			tok := tape.EncodeReplay(propName, choices, spans)
			wantPropHash := tape.PropHash(propName)
			wantSchemaHash := tape.SchemaHash(choices, spans)

			// PeekReplayPropHash must extract the exact PropHash.
			peeked, ok := tape.PeekReplayPropHash(tok)
			if !ok || peeked != wantPropHash {
				t.Fatalf("PeekReplayPropHash(%q) = (%08x, %v), want (%08x, true)", tok, peeked, ok, wantPropHash)
			}

			// DecodeReplay with default maxDraws (0 -> DefaultMaxDraws).
			dec, err := tape.DecodeReplay(tok, 0)
			if err != nil {
				t.Fatalf("DecodeReplay(%q, 0) failed: %v", tok, err)
			}
			if dec.Version != "v1" {
				t.Fatalf("Version = %q, want v1", dec.Version)
			}
			if dec.PropHash != wantPropHash {
				t.Fatalf("PropHash = %08x, want %08x", dec.PropHash, wantPropHash)
			}
			if dec.Count != len(choices) {
				t.Fatalf("Count = %d, want %d", dec.Count, len(choices))
			}
			if dec.SchemaHash != wantSchemaHash {
				t.Fatalf("SchemaHash = %016x, want %016x", dec.SchemaHash, wantSchemaHash)
			}
			if len(dec.Values) != len(choices) {
				t.Fatalf("len(Values) = %d, want %d", len(dec.Values), len(choices))
			}
			for i, c := range choices {
				if dec.Values[i] != c.Value {
					t.Fatalf("Values[%d] = %d, want %d", i, dec.Values[i], c.Value)
				}
			}

			// Whitespace wrapping and uppercase hex must decode identically.
			parts := strings.Split(tok, ":")
			upperTok := fmt.Sprintf(" \t\n%s:%s:%s:%s:%s\r\n ",
				parts[0],
				strings.ToUpper(parts[1]),
				parts[2],
				strings.ToUpper(parts[3]),
				strings.ToUpper(parts[4]),
			)
			decUpper, err := tape.DecodeReplay(upperTok, 0)
			if err != nil {
				t.Fatalf("DecodeReplay(upper+ws) failed: %v", err)
			}
			if decUpper.PropHash != dec.PropHash ||
				decUpper.Count != dec.Count ||
				decUpper.SchemaHash != dec.SchemaHash ||
				!slices.Equal(decUpper.Values, dec.Values) {
				t.Fatalf("upper+ws decoded differently: got %+v, want %+v", decUpper, dec)
			}

			// Exact maxDraws boundary & ErrTooManyChoices check.
			if len(choices) >= 1 {
				if _, err := tape.DecodeReplay(tok, len(choices)); err != nil {
					t.Fatalf("DecodeReplay at exact maxDraws=%d failed: %v", len(choices), err)
				}
			}
			if len(choices) >= 2 {
				limit := t.Draw("limit", gen.IntRange(1, len(choices)-1))
				_, err := tape.DecodeReplay(tok, limit)
				if !errors.Is(err, tape.ErrTooManyChoices) {
					t.Fatalf("DecodeReplay(count=%d, maxDraws=%d) err = %v, want ErrTooManyChoices", len(choices), limit, err)
				}
				_, err = tape.DecodeReplay(tok, len(choices)-1)
				if !errors.Is(err, tape.ErrTooManyChoices) {
					t.Fatalf("DecodeReplay(count=%d, maxDraws=%d) err = %v, want ErrTooManyChoices", len(choices), len(choices)-1, err)
				}
			}

			// EncodeFuzzBytes -> NewFuzzSource roundtrip invariant.
			fuzzBytes := tape.EncodeFuzzBytes(choices)
			fs := tape.NewFuzzSource(fuzzBytes, tape.Limits{})
			for i, c := range choices {
				got := fs.Draw(c.Max)
				if got != c.Value {
					t.Fatalf("EncodeFuzzBytes roundtrip mismatch at idx %d (max=%d): got %d, want %d", i, c.Max, got, c.Value)
				}
			}

			// Structured corruption mutations that MUST be rejected without panicking.
			mutKind := t.Draw("mutKind", gen.IntRange(0, 10))
			var mutated string
			switch mutKind {
			case 0: // drop a colon
				idx := t.Draw("colonIdx", gen.IntRange(0, 3))
				mutated = strings.Join(parts[:idx+1], ":") + strings.Join(parts[idx+1:], "")
			case 1: // extra colon field
				mutated = tok + ":00"
			case 2: // unsupported version
				ver := t.Draw("badVer", gen.OneOf("v0", "v2", "v9", "v99", "x1", ""))
				mutated = strings.Join([]string{ver, parts[1], parts[2], parts[3], parts[4]}, ":")
			case 3: // invalid propHash hex
				mutated = strings.Join([]string{parts[0], "zzzzzzzz", parts[2], parts[3], parts[4]}, ":")
			case 4: // invalid / negative count
				badCnt := t.Draw("badCnt", gen.OneOf("-1", "-999", "abc", ""))
				mutated = strings.Join([]string{parts[0], parts[1], badCnt, parts[3], parts[4]}, ":")
			case 5: // mismatched count
				wrongCount := len(choices) + 1
				if len(choices) > 0 && t.Draw("decCount", gen.Bool()) {
					wrongCount = len(choices) - 1
				}
				mutated = strings.Join([]string{parts[0], parts[1], strconv.Itoa(wrongCount), parts[3], parts[4]}, ":")
			case 6: // invalid schemaHash hex
				mutated = strings.Join([]string{parts[0], parts[1], parts[2], "0123456789abcdeg", parts[4]}, ":")
			case 7: // trailing hex byte in payload
				mutated = strings.Join([]string{parts[0], parts[1], parts[2], parts[3], parts[4] + "00"}, ":")
			case 8: // truncated payload (or invalid hex when empty)
				if len(parts[4]) > 0 {
					cut := t.Draw("cut", gen.IntRange(0, len(parts[4])-1))
					mutated = strings.Join([]string{parts[0], parts[1], parts[2], parts[3], parts[4][:cut]}, ":")
				} else {
					mutated = strings.Join([]string{parts[0], parts[1], parts[2], parts[3], "00"}, ":")
				}
			case 9: // overflowing uvarint (11 bytes) or unexpected payload for count=0
				if len(choices) > 0 {
					mutated = strings.Join([]string{parts[0], parts[1], "1", parts[3], "8080808080808080808001"}, ":")
				} else {
					mutated = strings.Join([]string{parts[0], parts[1], "0", parts[3], "ff"}, ":")
				}
			default: // truncated continuation varint or bad hex
				if len(choices) > 0 {
					mutated = strings.Join([]string{parts[0], parts[1], "1", parts[3], "80"}, ":")
				} else {
					mutated = strings.Join([]string{parts[0], parts[1], "1", parts[3], "zz"}, ":")
				}
			}

			if _, err := tape.DecodeReplay(mutated, 0); err == nil {
				t.Fatalf("DecodeReplay unexpectedly accepted mutated token (kind=%d): %q (orig=%q)", mutKind, mutated, tok)
			}
		}, homun.WithChecks(120), homun.WithNoCache())
	})

	t.Run("arbitrary_and_corrupted_strings_never_panic", func(t *testing.T) {
		homun.Check(t, func(t *homun.T) {
			raw := t.Draw("raw", gen.OneOfGen(
				gen.StringN(0, 64),
				gen.StringUTF8Edge(0, 32),
				homun.Custom(func(s *homun.Source) string {
					// Mutate a valid token at random byte positions.
					cs := s.Draw(gen.SliceOf(genChoice(), 0, 8))
					tok := tape.EncodeReplay("p", cs, nil)
					b := []byte(tok)
					if len(b) == 0 {
						return tok
					}
					op := s.Draw(gen.IntRange(0, 3))
					pos := s.Draw(gen.IntRange(0, len(b)-1))
					switch op {
					case 0: // truncate
						return string(b[:pos])
					case 1: // flip byte
						b[pos] ^= byte(s.Draw(gen.UintRange[uint8](1, 255)))
						return string(b)
					case 2: // delete byte
						return string(slices.Delete(b, pos, pos+1))
					default: // insert byte
						ins := s.Draw(gen.Byte())
						return string(slices.Insert(b, pos, ins))
					}
				}),
			))

			_, _ = tape.PeekReplayPropHash(raw)
			dec, err := tape.DecodeReplay(raw, 0)
			if err == nil {
				if dec.Version != "v1" {
					t.Fatalf("accepted non-v1 version %q from %q", dec.Version, raw)
				}
				if dec.Count < 0 || dec.Count != len(dec.Values) {
					t.Fatalf("inconsistent Count=%d len(Values)=%d from %q", dec.Count, len(dec.Values), raw)
				}
			}
		}, homun.WithChecks(120), homun.WithNoCache())
	})
}

func TestSchemaHashDeterminismAndSensitivityPBT(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		choices := t.Draw("choices", gen.SliceOf(genChoice(), 1, 20))
		spans := t.Draw("spans", gen.SliceOf(genSpan(), 1, 16))

		h1 := tape.SchemaHash(choices, spans)
		h2 := tape.SchemaHash(slices.Clone(choices), slices.Clone(spans))
		if h1 != h2 {
			t.Fatalf("SchemaHash non-deterministic: %016x != %016x", h1, h2)
		}

		// Changing Choice.Value without changing Choice.Max must NOT affect SchemaHash.
		diffVals := slices.Clone(choices)
		for i := range diffVals {
			if diffVals[i].Max > 0 {
				diffVals[i].Value = diffVals[i].Max - diffVals[i].Value
			}
		}
		if got := tape.SchemaHash(diffVals, spans); got != h1 {
			t.Fatalf("SchemaHash changed when only Choice.Value changed: %016x != %016x", got, h1)
		}

		// Mutating Choice.Max must change SchemaHash.
		ci := t.Draw("choiceIdx", gen.IntRange(0, len(choices)-1))
		mutMax := slices.Clone(choices)
		deltaMax := t.Draw("deltaMax", gen.UintRange[uint64](1, math.MaxUint64))
		mutMax[ci].Max ^= deltaMax
		if mutMax[ci].Max == choices[ci].Max {
			mutMax[ci].Max++
		}
		if got := tape.SchemaHash(mutMax, spans); got == h1 {
			t.Fatalf("SchemaHash failed to detect Choice[%d].Max change (%d -> %d)", ci, choices[ci].Max, mutMax[ci].Max)
		}

		// Adding a Choice must change SchemaHash.
		if got := tape.SchemaHash(append(slices.Clone(choices), tape.Choice{}), spans); got == h1 {
			t.Fatalf("SchemaHash failed to detect appended Choice")
		}

		// Mutating Span.Kind, Span.Start, Span.End, Span.Parent, Span.Label must each change SchemaHash.
		si := t.Draw("spanIdx", gen.IntRange(0, len(spans)-1))

		mutKind := slices.Clone(spans)
		mutKind[si].Kind = (mutKind[si].Kind + 1) % 3
		if got := tape.SchemaHash(choices, mutKind); got == h1 {
			t.Fatalf("SchemaHash failed to detect Span[%d].Kind change (%d -> %d)", si, spans[si].Kind, mutKind[si].Kind)
		}

		mutStart := slices.Clone(spans)
		mutStart[si].Start++
		if got := tape.SchemaHash(choices, mutStart); got == h1 {
			t.Fatalf("SchemaHash failed to detect Span[%d].Start change", si)
		}

		mutEnd := slices.Clone(spans)
		mutEnd[si].End++
		if got := tape.SchemaHash(choices, mutEnd); got == h1 {
			t.Fatalf("SchemaHash failed to detect Span[%d].End change", si)
		}

		mutParent := slices.Clone(spans)
		mutParent[si].Parent++
		if got := tape.SchemaHash(choices, mutParent); got == h1 {
			t.Fatalf("SchemaHash failed to detect Span[%d].Parent change", si)
		}

		mutLabel := slices.Clone(spans)
		mutLabel[si].Label += "x"
		if got := tape.SchemaHash(choices, mutLabel); got == h1 {
			t.Fatalf("SchemaHash failed to detect Span[%d].Label change (%q -> %q)", si, spans[si].Label, mutLabel[si].Label)
		}

		// Adding a Span must change SchemaHash.
		if got := tape.SchemaHash(choices, append(slices.Clone(spans), tape.Span{})); got == h1 {
			t.Fatalf("SchemaHash failed to detect appended Span")
		}

		// Label framing sensitivity: ("ab", "c") vs ("a", "bc") must hash differently.
		splitA := []tape.Span{
			{Start: 0, End: 1, Parent: -1, Kind: tape.SpanLabel, Label: "ab"},
			{Start: 0, End: 1, Parent: -1, Kind: tape.SpanLabel, Label: "c"},
		}
		splitB := []tape.Span{
			{Start: 0, End: 1, Parent: -1, Kind: tape.SpanLabel, Label: "a"},
			{Start: 0, End: 1, Parent: -1, Kind: tape.SpanLabel, Label: "bc"},
		}
		if tape.SchemaHash(choices, splitA) == tape.SchemaHash(choices, splitB) {
			t.Fatalf("SchemaHash collided on distinct Span.Label boundary split")
		}
	}, homun.WithChecks(120), homun.WithNoCache())
}

func runEvalSource(fn func(s *tape.Source) bool) func([]uint64) tape.EvalResult {
	return func(cand []uint64) tape.EvalResult {
		s := tape.NewShrinkSource(cand, tape.Limits{})
		outcome := tape.OutcomePass
		func() {
			defer func() {
				if r := recover(); r != nil {
					switch r.(type) {
					case tape.OverrunSignal:
						outcome = tape.OutcomeOverrun
					case tape.DiscardSignal:
						outcome = tape.OutcomeDiscard
					default:
						panic(r)
					}
				}
			}()
			if fn(s) {
				outcome = tape.OutcomeFail
			}
		}()
		s.CloseOpenSpans()
		return tape.EvalResult{
			Outcome:   outcome,
			Choices:   s.Choices(),
			Canonical: s.RawValues(),
			Spans:     s.Spans(),
			Sig:       tape.FailureSig{ID: "pbt_shrink"},
		}
	}
}

func TestShrinkerMonotonicityAndReplayPBT(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		scenario := t.Draw("scenario", gen.IntRange(0, 3))

		var (
			initTape []uint64
			runProp  func(s *tape.Source) bool
		)

		switch scenario {
		case 0:
			// Variable-length SpanElement list with threshold on sum or high-element count.
			maxVal := t.Draw("maxVal", gen.OneOf[uint64](7, 31, 255, 10000))
			elems := t.Draw("elems", gen.SliceOf(gen.UintRange[uint64](0, maxVal), 2, 12))
			// Ensure at least one element is non-zero so we can always calibrate a failing threshold.
			idx := t.Draw("boostIdx", gen.IntRange(0, len(elems)-1))
			if elems[idx] == 0 {
				elems[idx] = t.Draw("boostVal", gen.UintRange[uint64](1, maxVal))
			}

			var initSum uint64
			for _, v := range elems {
				initSum += v
			}
			predKind := t.Draw("listPred", gen.IntRange(0, 1))
			sumThresh := t.Draw("sumThresh", gen.UintRange[uint64](1, initSum))
			targetVal := elems[idx]
			if targetVal > 1 {
				targetVal = t.Draw("targetVal", gen.UintRange[uint64](1, targetVal))
			}

			for _, v := range elems {
				initTape = append(initTape, 1, v)
			}
			initTape = append(initTape, 0)

			runProp = func(s *tape.Source) bool {
				var sum uint64
				hits := 0
				for range 32 {
					sp := s.BeginSpan(tape.SpanElement, "")
					if !s.DrawBool(0.5) {
						s.CancelSpan(sp)
						break
					}
					v := s.Draw(maxVal)
					s.EndSpan(sp)
					sum += v
					if v >= targetVal {
						hits++
					}
				}
				if predKind == 0 {
					return sum >= sumThresh
				}
				return hits >= 1
			}

		case 1:
			// Fixed-length multi-choice vector with varied Max bounds (including math.MaxUint64)
			// and relational predicates.
			n := t.Draw("vecLen", gen.IntRange(2, 10))
			maxVals := make([]uint64, n)
			initTape = make([]uint64, n)
			for i := range n {
				maxVals[i] = t.Draw("vecMax", gen.OneOf[uint64](3, 15, 255, 10000, 1<<30, math.MaxUint64))
				initTape[i] = t.Draw("vecVal", gen.UintRange[uint64](0, maxVals[i]))
			}
			a := t.Draw("slotA", gen.IntRange(0, n-1))
			b := t.Draw("slotB", gen.IntRange(0, n-2))
			if b >= a {
				b++
			}
			predKind := t.Draw("vecPred", gen.IntRange(0, 2))
			switch predKind {
			case 0: // Pair sum threshold (overflow-safe)
				if initTape[a] == 0 && initTape[b] == 0 {
					initTape[a] = 1
				}
				loSum, hiSum := bits.Add64(initTape[a], initTape[b], 0)
				var thresh uint64
				if hiSum > 0 {
					thresh = t.Draw("pairThresh", gen.UintRange[uint64](1, math.MaxUint64))
				} else {
					thresh = t.Draw("pairThresh", gen.UintRange[uint64](1, loSum))
				}
				runProp = func(s *tape.Source) bool {
					vals := make([]uint64, n)
					for i := range n {
						vals[i] = s.Draw(maxVals[i])
					}
					sumLo, sumHi := bits.Add64(vals[a], vals[b], 0)
					return sumHi > 0 || sumLo >= thresh
				}
			case 1: // Conjunction threshold
				if initTape[a] == 0 {
					initTape[a] = 1
				}
				if initTape[b] == 0 {
					initTape[b] = 1
				}
				ta := t.Draw("ta", gen.UintRange[uint64](1, initTape[a]))
				tb := t.Draw("tb", gen.UintRange[uint64](1, initTape[b]))
				runProp = func(s *tape.Source) bool {
					vals := make([]uint64, n)
					for i := range n {
						vals[i] = s.Draw(maxVals[i])
					}
					return vals[a] >= ta && vals[b] >= tb
				}
			default: // Correlated equal non-zero pair (exercises Pass 4 equal-value shrink)
				commonMax := min(maxVals[a], maxVals[b])
				maxVals[a] = commonMax
				maxVals[b] = commonMax
				v := t.Draw("eqVal", gen.UintRange[uint64](1, commonMax))
				initTape[a] = v
				initTape[b] = v
				minEq := t.Draw("minEq", gen.UintRange[uint64](1, v))
				runProp = func(s *tape.Source) bool {
					vals := make([]uint64, n)
					for i := range n {
						vals[i] = s.Draw(maxVals[i])
					}
					for i := range vals {
						for j := i + 1; j < len(vals); j++ {
							if vals[i] >= minEq && vals[i] == vals[j] {
								return true
							}
						}
					}
					return false
				}
			}

		case 2:
			// Nested SpanElement lists (exercises Stage 1 ddmin + Stage 2 SpanMerge).
			outerLen := t.Draw("outerLen", gen.IntRange(1, 4))
			totalElems := 0
			var totalSum uint64
			for range outerLen {
				initTape = append(initTape, 1) // continue outer
				innerLen := t.Draw("innerLen", gen.IntRange(1, 4))
				for range innerLen {
					v := t.Draw("nestedVal", gen.UintRange[uint64](0, 63))
					initTape = append(initTape, 1, v)
					totalElems++
					totalSum += v
				}
				initTape = append(initTape, 0) // stop inner
			}
			initTape = append(initTape, 0) // stop outer

			minElems := t.Draw("minElems", gen.IntRange(1, totalElems))
			var minSum uint64
			if totalSum > 0 {
				minSum = t.Draw("minSum", gen.UintRange[uint64](0, totalSum))
			}

			runProp = func(s *tape.Source) bool {
				count := 0
				var sum uint64
				for range 16 {
					spOuter := s.BeginSpan(tape.SpanElement, "")
					if !s.DrawBool(0.5) {
						s.CancelSpan(spOuter)
						break
					}
					for range 16 {
						spInner := s.BeginSpan(tape.SpanElement, "")
						if !s.DrawBool(0.5) {
							s.CancelSpan(spInner)
							break
						}
						v := s.Draw(63)
						s.EndSpan(spInner)
						count++
						sum += v
					}
					s.EndSpan(spOuter)
				}
				return count >= minElems && sum >= minSum
			}

		default:
			// Recursive SpanNode binary tree (exercises Pass 2.5 SpanNode unwrap).
			var encodeTree func(depth int) (nodes int, maxLeaf uint64)
			encodeTree = func(depth int) (int, uint64) {
				if depth >= 3 || (depth > 0 && t.Draw("isLeaf", gen.Bool())) {
					v := t.Draw("leafVal", gen.UintRange[uint64](0, 63))
					initTape = append(initTape, 0, v)
					return 1, v
				}
				initTape = append(initTape, 1)
				ln, lm := encodeTree(depth + 1)
				rn, rm := encodeTree(depth + 1)
				return 1 + ln + rn, max(lm, rm)
			}
			initNodes, initMaxLeaf := encodeTree(0)
			minNodes := t.Draw("minNodes", gen.IntRange(1, initNodes))
			var minLeaf uint64
			if initMaxLeaf > 0 {
				minLeaf = t.Draw("minLeaf", gen.UintRange[uint64](0, initMaxLeaf))
			}

			var evalTree func(s *tape.Source, depth int) (int, uint64)
			evalTree = func(s *tape.Source, depth int) (int, uint64) {
				sp := s.BeginSpan(tape.SpanNode, "node")
				defer s.EndSpan(sp)
				isBranch := s.DrawBool(0.5)
				if !isBranch || depth >= 4 {
					v := s.Draw(63)
					return 1, v
				}
				ln, lm := evalTree(s, depth+1)
				rn, rm := evalTree(s, depth+1)
				return 1 + ln + rn, max(lm, rm)
			}

			runProp = func(s *tape.Source) bool {
				nodes, maxLeaf := evalTree(s, 0)
				return nodes >= minNodes && maxLeaf >= minLeaf
			}
		}

		eval := runEvalSource(runProp)
		initRes := eval(initTape)
		if initRes.Outcome != tape.OutcomeFail {
			t.Fatalf("scenario %d: initial tape %v did not fail (outcome=%s)", scenario, initTape, initRes.Outcome)
		}

		res := tape.Shrink(initRes, tape.ShrinkConfig{MaxRuns: 300}, eval)

		// (a) Shrunk result must not be flaky and must strictly preserve failure.
		if res.Status == tape.ShrinkFlaky {
			t.Fatalf("scenario %d: deterministic evaluator reported ShrinkFlaky (init=%v, best=%v)", scenario, initRes.Canonical, res.Best)
		}
		recheck := eval(res.Best)
		if recheck.Outcome != tape.OutcomeFail {
			t.Fatalf("scenario %d: shrunk tape %v does not preserve failure (outcome=%s)", scenario, res.Best, recheck.Outcome)
		}
		// When converged, no single choice decrement may yield a strictly smaller failing tape.
		if res.Status == tape.ShrinkConverged {
			for i := range res.Best {
				if res.Best[i] == 0 {
					continue
				}
				decCand := slices.Clone(res.Best)
				decCand[i]--
				decOut := eval(decCand)
				if decOut.Outcome == tape.OutcomeFail && tape.ShortlexLess(decOut.Canonical, res.Best) {
					t.Fatalf("scenario %d: ShrinkConverged tape %v still shrinks at idx %d -> %v",
						scenario, res.Best, i, decOut.Canonical)
				}
			}
		}

		// (b) Shrunk tape must be <= original tape in shortlex order and consistent with BestChoices.
		if tape.ShortlexLess(initRes.Canonical, res.Best) {
			t.Fatalf("scenario %d: shortlex monotonicity violated: best=%v > init=%v", scenario, res.Best, initRes.Canonical)
		}
		if len(res.Best) != len(res.BestChoices) {
			t.Fatalf("scenario %d: len(Best)=%d != len(BestChoices)=%d", scenario, len(res.Best), len(res.BestChoices))
		}
		for i, c := range res.BestChoices {
			if res.Best[i] != c.Value {
				t.Fatalf("scenario %d: Best[%d]=%d != BestChoices[%d].Value=%d", scenario, i, res.Best[i], i, c.Value)
			}
			if c.Value > c.Max {
				t.Fatalf("scenario %d: BestChoices[%d] invalid: Value=%d > Max=%d", scenario, i, c.Value, c.Max)
			}
		}

		// (c) Encoding + decoding the shrunk tape must strictly replay the exact failure.
		tok := tape.EncodeReplay("pbt_shrink", res.BestChoices, res.BestSpans)
		dec, err := tape.DecodeReplay(tok, 0)
		if err != nil {
			t.Fatalf("scenario %d: DecodeReplay(%q) failed: %v", scenario, tok, err)
		}
		if !slices.Equal(dec.Values, res.Best) {
			t.Fatalf("scenario %d: decoded values %v != shrunk Best %v", scenario, dec.Values, res.Best)
		}
		if dec.Count != len(res.Best) {
			t.Fatalf("scenario %d: decoded Count=%d != len(Best)=%d", scenario, dec.Count, len(res.Best))
		}
		wantSchema := tape.SchemaHash(res.BestChoices, res.BestSpans)
		if dec.SchemaHash != wantSchema {
			t.Fatalf("scenario %d: decoded SchemaHash=%016x != want %016x", scenario, dec.SchemaHash, wantSchema)
		}

		rs := tape.NewReplaySource(dec.Values, tape.Limits{})
		failed := runProp(rs)
		rs.CloseOpenSpans()
		if !failed {
			t.Fatalf("scenario %d: strict ModeReplay of %q did not reproduce failure", scenario, tok)
		}
		if v := rs.ValidateReplay(dec.Count, dec.SchemaHash); v != tape.OutcomePass {
			t.Fatalf("scenario %d: ValidateReplay(%q) = %s, want pass", scenario, tok, v)
		}
		if !slices.Equal(rs.RawValues(), res.Best) {
			t.Fatalf("scenario %d: replayed raw values %v != Best %v", scenario, rs.RawValues(), res.Best)
		}
	}, homun.WithChecks(80), homun.WithNoCache())
}
