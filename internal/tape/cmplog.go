package tape

import (
	"math"
	"math/rand/v2"
	"slices"
	"unicode/utf8"
)

// CmpKind identifies the operand representation of a comparison observation.
type CmpKind uint8

const (
	CmpSigned CmpKind = iota
	CmpUnsigned
	CmpString
)

// CmpOp identifies the comparison operator of an observation.
type CmpOp uint8

const (
	CmpOpEq CmpOp = iota
	CmpOpNe
	CmpOpLt
	CmpOpLe
	CmpOpGt
	CmpOpGe
)

// CmpEntry describes a single comparison observed during a property execution.
type CmpEntry struct {
	SiteID uint32
	Kind   CmpKind
	Op     CmpOp
	A      uint64 // Signed int64 values are bit-cast via uint64(int64(v)).
	B      uint64
	StrA   string
	StrB   string
}

const (
	cmpAlphaNumChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	cmpASCIIChars    = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 !\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~\t\n"
	cmpUnicodeMax    = uint64(0x10FFFF - (0xDFFF - 0xD800 + 1))
)

var (
	cmpAlphaNumIdx [256]int16
	cmpASCIIIdx    [256]int16
)

func init() {
	for i := range cmpAlphaNumIdx {
		cmpAlphaNumIdx[i] = -1
		cmpASCIIIdx[i] = -1
	}
	for i := 0; i < len(cmpAlphaNumChars); i++ {
		cmpAlphaNumIdx[cmpAlphaNumChars[i]] = int16(i)
	}
	for i := 0; i < len(cmpASCIIChars); i++ {
		cmpASCIIIdx[cmpASCIIChars[i]] = int16(i)
	}
}

// zigzagSigned matches gen/numbers.go's symmetric ZigZag encoding for signed integers
// spanning zero (0 -> 0, v > 0 -> 2*v-1, v < 0 -> 2*(-v), MinInt64 -> MaxUint64).
func zigzagSigned(v int64) uint64 {
	if v == 0 {
		return 0
	}
	if v > 0 {
		return 2*uint64(v) - 1
	}
	if v == math.MinInt64 {
		return math.MaxUint64
	}
	return 2 * uint64(-v)
}

type intMutationCand struct {
	idx    int
	newVal uint64
}

type strEncKind uint8

const (
	strEncUnknown  strEncKind = iota
	strEncBytes               // [continue(1), byte(Max=255)]
	strEncASCII               // [continue(1), asciiRank(Max=96)]
	strEncAlphaNum            // [continue(1), alphaNumRank(Max=61)]
	strEncUTF8                // [continue(1), bucket(Max=1), asciiRank(Max=96) | unicodeRank(Max=cmpUnicodeMax)]
)

type strMutationCand struct {
	repIdx int
	enc    strEncKind
	target string
}

// MutateCmpLog applies Redqueen-style comparison-operand guided mutation to parent using
// observed comparison entries. It solves homun/gen's integer encodings (direct/unsigned,
// positive/negative offset IntRange deltas, and symmetric ZigZag) and string/bytes Repeat
// encodings (Bytes, StringN, StringAlphaNum, StringUTF8).
//
// Exact input-to-operand matches are strongly preferred over offset-delta and blind
// fallback injections so loop counters do not drown out true branch predicates.
func MutateCmpLog(parent TargetTape, entries []CmpEntry, rng *rand.Rand, maxDraws int) ([]uint64, bool) {
	if maxDraws <= 0 {
		maxDraws = DefaultMaxDraws
	}
	if len(entries) == 0 || (len(parent.Choices) == 0 && len(parent.Repeats) == 0) {
		return nil, false
	}

	var (
		exactInt    []intMutationCand
		offsetInt   []intMutationCand
		fallbackInt []intMutationCand

		exactStr    []strMutationCand
		fallbackStr []strMutationCand
	)

	// Pre-decode any string/bytes RepeatMeta frames once per call.
	type decodedRepeat struct {
		repIdx  int
		enc     strEncKind
		decoded string
		empty   bool
	}
	var strRepeats []decodedRepeat
	hasStrEntries := false
	for _, e := range entries {
		if e.Kind == CmpString {
			hasStrEntries = true
			break
		}
	}
	if hasStrEntries && len(parent.Repeats) > 0 {
		for ri, r := range parent.Repeats {
			if len(r.Elems) == 0 {
				if r.OptionalStopIdx >= 0 && r.OptionalStopIdx < len(parent.Raw) {
					strRepeats = append(strRepeats, decodedRepeat{repIdx: ri, empty: true})
				}
				continue
			}
			if enc, dec, ok := decodeStringRepeat(parent, r); ok {
				strRepeats = append(strRepeats, decodedRepeat{repIdx: ri, enc: enc, decoded: dec})
			}
		}
	}

	const maxCandsPerTier = 64

	for _, e := range entries {
		switch e.Kind {
		case CmpSigned, CmpUnsigned:
			pairs := intCmpTargets(e)
			for _, p := range pairs {
				collectIntCands(parent, e.Kind == CmpSigned, p.obs, p.target,
					&exactInt, &offsetInt, &fallbackInt, maxCandsPerTier)
			}

		case CmpString:
			if len(strRepeats) == 0 || e.StrA == e.StrB {
				continue
			}
			// Try both directions: StrA -> StrB and StrB -> StrA.
			type strPair struct{ obs, target string }
			for _, sp := range []strPair{{e.StrA, e.StrB}, {e.StrB, e.StrA}} {
				for _, sr := range strRepeats {
					r := parent.Repeats[sr.repIdx]
					if sr.empty {
						if sp.obs == "" && sp.target != "" {
							for _, enc := range []strEncKind{strEncUTF8, strEncASCII, strEncAlphaNum, strEncBytes} {
								if canEncodeString(sp.target, enc, r) && len(exactStr) < maxCandsPerTier {
									exactStr = append(exactStr, strMutationCand{repIdx: sr.repIdx, enc: enc, target: sp.target})
								}
							}
						}
						continue
					}
					if !canEncodeString(sp.target, sr.enc, r) {
						continue
					}
					if sr.decoded == sp.obs {
						if len(exactStr) < maxCandsPerTier {
							exactStr = append(exactStr, strMutationCand{repIdx: sr.repIdx, enc: sr.enc, target: sp.target})
						}
					} else if sp.target != "" && len(fallbackStr) < maxCandsPerTier {
						fallbackStr = append(fallbackStr, strMutationCand{repIdx: sr.repIdx, enc: sr.enc, target: sp.target})
					}
				}
			}
		}
	}

	// Tiered selection:
	//   1. Exact matches (exactInt / exactStr) — highest accuracy, solves magic constants & strings in 1 shot.
	//   2. Offset-delta matches (offsetInt) — solves positive/negative offset IntRange & asymmetric ZigZag tails.
	//   3. Fallback injections (fallbackInt / fallbackStr) — handles transformed operands (e.g. ToUpper(s), x+k).
	hasExact := len(exactInt)+len(exactStr) > 0
	hasOffset := len(offsetInt) > 0
	hasFallback := len(fallbackInt)+len(fallbackStr) > 0

	tryExact := func() ([]uint64, bool) {
		total := len(exactInt) + len(exactStr)
		if total == 0 {
			return nil, false
		}
		pick := rng.N(total)
		if pick < len(exactInt) {
			return applyIntCand(parent, exactInt[pick]), true
		}
		return applyStrCand(parent, exactStr[pick-len(exactInt)], maxDraws)
	}
	tryOffset := func() ([]uint64, bool) {
		if len(offsetInt) == 0 {
			return nil, false
		}
		return applyIntCand(parent, offsetInt[rng.N(len(offsetInt))]), true
	}
	tryFallback := func() ([]uint64, bool) {
		total := len(fallbackInt) + len(fallbackStr)
		if total == 0 {
			return nil, false
		}
		pick := rng.N(total)
		if pick < len(fallbackInt) {
			return applyIntCand(parent, fallbackInt[pick]), true
		}
		return applyStrCand(parent, fallbackStr[pick-len(fallbackInt)], maxDraws)
	}

	roll := rng.N(100)
	if hasExact && (roll < 80 || (!hasOffset && !hasFallback)) {
		if out, ok := tryExact(); ok {
			return out, true
		}
	}
	if hasOffset && (roll < 92 || !hasFallback) {
		if out, ok := tryOffset(); ok {
			return out, true
		}
	}
	if hasFallback {
		if out, ok := tryFallback(); ok {
			return out, true
		}
	}
	if hasExact {
		return tryExact()
	}
	if hasOffset {
		return tryOffset()
	}
	return nil, false
}

type intPair struct {
	obs    uint64
	target uint64
}

func intCmpTargets(e CmpEntry) []intPair {
	var out []intPair
	add := func(obs, tgt uint64) {
		if obs == tgt {
			return
		}
		out = append(out, intPair{obs: obs, target: tgt})
	}
	if e.Kind == CmpSigned {
		a, b := int64(e.A), int64(e.B)
		switch e.Op {
		case CmpOpEq:
			if a != b {
				add(e.A, e.B)
				add(e.B, e.A)
			}
		case CmpOpNe:
			if a != b {
				// Hit the false branch of `a != b` (e.g. `if magic != MAGIC { return }`).
				add(e.A, e.B)
				add(e.B, e.A)
			} else {
				if b < math.MaxInt64 {
					add(e.A, uint64(b+1))
				}
				if b > math.MinInt64 {
					add(e.A, uint64(b-1))
				}
			}
		case CmpOpLt, CmpOpGe:
			if a < b {
				add(e.A, e.B)
				if a > math.MinInt64 {
					add(e.B, uint64(a))
				}
			} else {
				if b > math.MinInt64 {
					add(e.A, uint64(b-1))
				}
				if a < math.MaxInt64 {
					add(e.B, uint64(a+1))
				}
			}
		case CmpOpLe, CmpOpGt:
			if a <= b {
				if b < math.MaxInt64 {
					add(e.A, uint64(b+1))
				}
				if a > math.MinInt64 {
					add(e.B, uint64(a-1))
				}
			} else {
				add(e.A, e.B)
				add(e.B, e.A)
			}
		}
		return out
	}

	// Unsigned comparisons.
	a, b := e.A, e.B
	switch e.Op {
	case CmpOpEq:
		if a != b {
			add(a, b)
			add(b, a)
		}
	case CmpOpNe:
		if a != b {
			add(a, b)
			add(b, a)
		} else {
			if b < math.MaxUint64 {
				add(a, b+1)
			}
			if b > 0 {
				add(a, b-1)
			}
		}
	case CmpOpLt, CmpOpGe:
		if a < b {
			add(a, b)
			add(b, a)
		} else {
			if b > 0 {
				add(a, b-1)
			}
			if a < math.MaxUint64 {
				add(b, a+1)
			}
		}
	case CmpOpLe, CmpOpGt:
		if a <= b {
			if b < math.MaxUint64 {
				add(a, b+1)
			}
			if a > 0 {
				add(b, a-1)
			}
		} else {
			add(a, b)
			add(b, a)
		}
	}
	return out
}

func collectIntCands(
	parent TargetTape,
	signed bool,
	obs, target uint64,
	exactOut, offsetOut, fallbackOut *[]intMutationCand,
	limit int,
) {
	zzObs := uint64(0)
	zzTgt := uint64(0)
	if signed {
		zzObs = zigzagSigned(int64(obs))
		zzTgt = zigzagSigned(int64(target))
	}

	// Signed magnitude/sign delta between obs and target, without overflow.
	var (
		deltaMag uint64
		deltaPos bool
	)
	if signed {
		sa, sb := int64(obs), int64(target)
		if sb >= sa {
			deltaPos = true
			deltaMag = uint64(sb) - uint64(sa)
		} else {
			deltaPos = false
			deltaMag = uint64(sa) - uint64(sb)
		}
	} else {
		if target >= obs {
			deltaPos = true
			deltaMag = target - obs
		} else {
			deltaPos = false
			deltaMag = obs - target
		}
	}

	for i, c := range parent.Choices {
		if c.Max == 0 || i >= len(parent.Raw) {
			continue
		}
		raw := parent.Raw[i]

		// 1. Direct / unsigned exact match (Uint*, IntRange(0, hi)).
		if raw == obs && target <= c.Max && target != raw {
			if len(*exactOut) < limit {
				*exactOut = append(*exactOut, intMutationCand{idx: i, newVal: target})
			}
			continue
		}
		// 2. Symmetric ZigZag exact match (Int*, IntRange(-M, M)).
		if signed && raw == zzObs && zzTgt <= c.Max && zzTgt != raw {
			if len(*exactOut) < limit {
				*exactOut = append(*exactOut, intMutationCand{idx: i, newVal: zzTgt})
			}
			continue
		}

		// 3. Positive-offset / positive-tail delta: rank' = raw + (target - obs).
		if deltaMag > 0 && c.Max >= 16 && len(*offsetOut) < limit {
			if cand, ok := addSignedDelta(raw, c.Max, deltaMag, deltaPos); ok && cand != raw {
				*offsetOut = append(*offsetOut, intMutationCand{idx: i, newVal: cand})
			}
			// 4. Negative-offset / negative-tail delta: rank' = raw - (target - obs).
			if signed && len(*offsetOut) < limit {
				if cand, ok := addSignedDelta(raw, c.Max, deltaMag, !deltaPos); ok && cand != raw {
					*offsetOut = append(*offsetOut, intMutationCand{idx: i, newVal: cand})
				}
			}
		}

		// 5. Fallback direct / ZigZag injection for choices wide enough to hold target.
		if len(*fallbackOut) < limit && c.Max >= 16 {
			if target <= c.Max && target != raw {
				*fallbackOut = append(*fallbackOut, intMutationCand{idx: i, newVal: target})
			}
			if signed && zzTgt <= c.Max && zzTgt != raw && zzTgt != target && len(*fallbackOut) < limit {
				*fallbackOut = append(*fallbackOut, intMutationCand{idx: i, newVal: zzTgt})
			}
		}
	}
}

func addSignedDelta(raw, maxVal, mag uint64, pos bool) (uint64, bool) {
	if pos {
		if mag > maxVal-raw {
			return 0, false
		}
		return raw + mag, true
	}
	if mag > raw {
		return 0, false
	}
	return raw - mag, true
}

func applyIntCand(parent TargetTape, cand intMutationCand) []uint64 {
	out := slices.Clone(parent.Raw)
	out[cand.idx] = cand.newVal
	return out
}

func decodeStringRepeat(parent TargetTape, r RepeatMeta) (strEncKind, string, bool) {
	nChoices := len(parent.Choices)
	if len(r.Elems) == 0 {
		return strEncUnknown, "", false
	}
	first := r.Elems[0]
	if first.Start < 0 || first.End > nChoices || first.Start >= first.End {
		return strEncUnknown, "", false
	}
	if parent.Choices[first.Start].Max != 1 {
		return strEncUnknown, "", false
	}

	var enc strEncKind
	switch first.End - first.Start {
	case 2:
		switch parent.Choices[first.Start+1].Max {
		case 255:
			enc = strEncBytes
		case uint64(len(cmpASCIIChars) - 1):
			enc = strEncASCII
		case uint64(len(cmpAlphaNumChars) - 1):
			enc = strEncAlphaNum
		default:
			return strEncUnknown, "", false
		}
	case 3:
		c1 := parent.Choices[first.Start+1]
		c2 := parent.Choices[first.Start+2]
		if c1.Max == 1 && ((c1.Value == 0 && c2.Max == uint64(len(cmpASCIIChars)-1)) || (c1.Value == 1 && c2.Max == cmpUnicodeMax)) {
			enc = strEncUTF8
		} else {
			return strEncUnknown, "", false
		}
	default:
		return strEncUnknown, "", false
	}

	buf := make([]byte, 0, len(r.Elems)*2)
	for _, e := range r.Elems {
		if e.Start < 0 || e.End > nChoices || parent.Choices[e.Start].Max != 1 {
			return strEncUnknown, "", false
		}
		switch enc {
		case strEncBytes:
			if e.End-e.Start != 2 || parent.Choices[e.Start+1].Max != 255 {
				return strEncUnknown, "", false
			}
			buf = append(buf, byte(parent.Choices[e.Start+1].Value))
		case strEncASCII:
			if e.End-e.Start != 2 || parent.Choices[e.Start+1].Max != uint64(len(cmpASCIIChars)-1) {
				return strEncUnknown, "", false
			}
			v := parent.Choices[e.Start+1].Value
			if int(v) >= len(cmpASCIIChars) {
				return strEncUnknown, "", false
			}
			buf = append(buf, cmpASCIIChars[v])
		case strEncAlphaNum:
			if e.End-e.Start != 2 || parent.Choices[e.Start+1].Max != uint64(len(cmpAlphaNumChars)-1) {
				return strEncUnknown, "", false
			}
			v := parent.Choices[e.Start+1].Value
			if int(v) >= len(cmpAlphaNumChars) {
				return strEncUnknown, "", false
			}
			buf = append(buf, cmpAlphaNumChars[v])
		case strEncUTF8:
			if e.End-e.Start != 3 || parent.Choices[e.Start+1].Max != 1 {
				return strEncUnknown, "", false
			}
			bkt := parent.Choices[e.Start+1].Value
			c2 := parent.Choices[e.Start+2]
			if bkt == 0 {
				if c2.Max != uint64(len(cmpASCIIChars)-1) || int(c2.Value) >= len(cmpASCIIChars) {
					return strEncUnknown, "", false
				}
				buf = append(buf, cmpASCIIChars[c2.Value])
			} else {
				if c2.Max != cmpUnicodeMax || c2.Value > cmpUnicodeMax {
					return strEncUnknown, "", false
				}
				rn := rune(c2.Value)
				if rn >= 0xD800 {
					rn += 0xE000 - 0xD800
				}
				if !utf8.ValidRune(rn) {
					rn = 'a'
				}
				buf = utf8.AppendRune(buf, rn)
			}
		}
	}
	return enc, string(buf), true
}

func canEncodeString(target string, enc strEncKind, r RepeatMeta) bool {
	var count int
	switch enc {
	case strEncBytes:
		count = len(target)
	case strEncASCII:
		for i := 0; i < len(target); i++ {
			if cmpASCIIIdx[target[i]] < 0 {
				return false
			}
		}
		count = len(target)
	case strEncAlphaNum:
		for i := 0; i < len(target); i++ {
			if cmpAlphaNumIdx[target[i]] < 0 {
				return false
			}
		}
		count = len(target)
	case strEncUTF8:
		if !utf8.ValidString(target) {
			return false
		}
		count = utf8.RuneCountInString(target)
	default:
		return false
	}
	if count < r.MinLen {
		return false
	}
	if r.MaxLen > 0 && count > r.MaxLen {
		return false
	}
	return true
}

func applyStrCand(parent TargetTape, cand strMutationCand, maxDraws int) ([]uint64, bool) {
	if cand.repIdx < 0 || cand.repIdx >= len(parent.Repeats) {
		return nil, false
	}
	r := parent.Repeats[cand.repIdx]
	nRaw := len(parent.Raw)

	var frameStart, frameEnd int
	if len(r.Elems) > 0 {
		frameStart = r.Elems[0].Start
		frameEnd = r.Elems[len(r.Elems)-1].End
		if r.OptionalStopIdx >= frameEnd && r.OptionalStopIdx < nRaw {
			frameEnd = r.OptionalStopIdx + 1
		} else if len(r.Elems) == r.MaxLen && frameEnd < len(parent.Choices) && parent.Choices[frameEnd].Max == 0 {
			// Include the trailing Draw(0) stop marker emitted at maxLen.
			frameEnd++
		}
	} else if r.OptionalStopIdx >= 0 && r.OptionalStopIdx < nRaw {
		frameStart = r.OptionalStopIdx
		frameEnd = r.OptionalStopIdx + 1
	} else {
		return nil, false
	}
	if frameStart < 0 || frameEnd > nRaw || frameStart > frameEnd {
		return nil, false
	}

	var encoded []uint64
	switch cand.enc {
	case strEncBytes:
		encoded = make([]uint64, 0, len(cand.target)*2+1)
		for i := 0; i < len(cand.target); i++ {
			encoded = append(encoded, 1, uint64(cand.target[i]))
		}
	case strEncASCII:
		encoded = make([]uint64, 0, len(cand.target)*2+1)
		for i := 0; i < len(cand.target); i++ {
			idx := cmpASCIIIdx[cand.target[i]]
			if idx < 0 {
				return nil, false
			}
			encoded = append(encoded, 1, uint64(idx))
		}
	case strEncAlphaNum:
		encoded = make([]uint64, 0, len(cand.target)*2+1)
		for i := 0; i < len(cand.target); i++ {
			idx := cmpAlphaNumIdx[cand.target[i]]
			if idx < 0 {
				return nil, false
			}
			encoded = append(encoded, 1, uint64(idx))
		}
	case strEncUTF8:
		encoded = make([]uint64, 0, utf8.RuneCountInString(cand.target)*3+1)
		for _, rn := range cand.target {
			if rn >= 0 && rn < 256 && cmpASCIIIdx[byte(rn)] >= 0 {
				encoded = append(encoded, 1, 0, uint64(cmpASCIIIdx[byte(rn)]))
			} else if utf8.ValidRune(rn) {
				rank := uint64(rn)
				if rn >= 0xE000 {
					rank -= 0xE000 - 0xD800
				}
				encoded = append(encoded, 1, 1, rank)
			} else {
				return nil, false
			}
		}
	default:
		return nil, false
	}
	// Always append the single stop choice (DrawContinue -> 0 when count < maxLen, or Draw(0) when count == maxLen).
	encoded = append(encoded, 0)

	newLen := frameStart + len(encoded) + (nRaw - frameEnd)
	if newLen > maxDraws {
		return nil, false
	}
	out := make([]uint64, 0, newLen)
	out = append(out, parent.Raw[:frameStart]...)
	out = append(out, encoded...)
	out = append(out, parent.Raw[frameEnd:]...)
	return out, true
}
