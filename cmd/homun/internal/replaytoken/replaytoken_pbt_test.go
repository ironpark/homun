package replaytoken_test

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ironpark/homun/cmd/homun/internal/replaytoken"
)

func encodeCanonicalV1(propHash uint32, schemaHash uint64, values []uint64) string {
	var raw []byte
	var tmp [binary.MaxVarintLen64]byte
	for _, v := range values {
		n := binary.PutUvarint(tmp[:], v)
		raw = append(raw, tmp[:n]...)
	}
	return fmt.Sprintf("v1:%08x:%d:%016x:%s", propHash, len(values), schemaHash, hex.EncodeToString(raw))
}

func randomChoiceValue(rng *rand.Rand) uint64 {
	switch rng.IntN(10) {
	case 0:
		return 0
	case 1:
		return 1
	case 2:
		return 127 // max 1-byte uvarint
	case 3:
		return 128 // min 2-byte uvarint
	case 4:
		return 16383 // max 2-byte uvarint
	case 5:
		return 16384 // min 3-byte uvarint
	case 6:
		return math.MaxUint32
	case 7:
		return 1 << 63
	case 8:
		return math.MaxUint64
	default:
		bits := rng.IntN(64) + 1
		if bits == 64 {
			return rng.Uint64()
		}
		return rng.Uint64N(uint64(1) << bits)
	}
}

func randomPropHash(rng *rand.Rand) uint32 {
	switch rng.IntN(6) {
	case 0:
		return 0
	case 1:
		return 1
	case 2:
		return 0x0000ffff
	case 3:
		return math.MaxUint32
	default:
		return rng.Uint32()
	}
}

func randomSchemaHash(rng *rand.Rand) uint64 {
	switch rng.IntN(6) {
	case 0:
		return 0
	case 1:
		return 1
	case 2:
		return 0x00000000ffffffff
	case 3:
		return math.MaxUint64
	default:
		return rng.Uint64()
	}
}

func randomValues(rng *rand.Rand) []uint64 {
	var n int
	switch rng.IntN(5) {
	case 0:
		n = 0
	case 1:
		n = 1
	case 2:
		n = 2 + rng.IntN(7)
	case 3:
		n = 9 + rng.IntN(24)
	default:
		n = 33 + rng.IntN(64)
	}
	vals := make([]uint64, n)
	for i := range vals {
		vals[i] = randomChoiceValue(rng)
	}
	return vals
}

func randomWhitespace(rng *rand.Rand) string {
	ws := []string{"", " ", "\t", "\n", "\r\n", "  \t\n ", "\v\f"}
	return ws[rng.IntN(len(ws))]
}

func mixHexCase(rng *rand.Rand, s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'f' && rng.IntN(2) == 1 {
			b[i] = c - ('a' - 'A')
		}
	}
	return string(b)
}

func TestReplayTokenParseRoundtripAndCanonicalPBT(t *testing.T) {
	const (
		seed1  uint64 = 0x517cc1b727220a95
		seed2  uint64 = 0x9e3779b97f4a7c15
		trials        = 800
	)
	rng := rand.New(rand.NewPCG(seed1, seed2))

	for trial := range trials {
		propHash := randomPropHash(rng)
		schemaHash := randomSchemaHash(rng)
		vals := randomValues(rng)
		canonical := encodeCanonicalV1(propHash, schemaHash, vals)
		wantPropHex := fmt.Sprintf("%08x", propHash)
		wantSchemaHex := fmt.Sprintf("%016x", schemaHash)

		// 1. Canonical strict parse with DecodeValues=true.
		strictOpts := replaytoken.ParseOptions{StrictHexLen: true, DecodeValues: true}
		tok := replaytoken.Parse(canonical, strictOpts)
		if tok.Status != replaytoken.StatusValid {
			t.Fatalf("seed=(%#x,%#x) trial=%d: canonical parse failed: status=%v reason=%q tok=%q",
				seed1, seed2, trial, tok.Status, tok.Reason, canonical)
		}
		if tok.Version != "v1" ||
			tok.Raw != canonical ||
			tok.Canonical != canonical ||
			tok.PropHash != propHash ||
			tok.PropHashHex != wantPropHex ||
			tok.Count != len(vals) ||
			tok.SchemaHash != schemaHash ||
			tok.SchemaHashHex != wantSchemaHex ||
			!slices.Equal(tok.Values, vals) {
			t.Fatalf("seed=(%#x,%#x) trial=%d: canonical decode mismatch: got %+v, want prop=%08x count=%d schema=%016x vals=%v",
				seed1, seed2, trial, tok, propHash, len(vals), schemaHash, vals)
		}

		// 2. DecodeValues=false must leave Values nil while preserving metadata and Canonical.
		noDecode := replaytoken.Parse(canonical, replaytoken.ParseOptions{StrictHexLen: true, DecodeValues: false})
		if noDecode.Status != replaytoken.StatusValid || noDecode.Values != nil || noDecode.Canonical != canonical || noDecode.Count != len(vals) {
			t.Fatalf("seed=(%#x,%#x) trial=%d: DecodeValues=false mismatch: %+v", seed1, seed2, trial, noDecode)
		}

		// 3. Whitespace wrapping + mixed/uppercase hex roundtrip & Canonical idempotence.
		parts := strings.Split(canonical, ":")
		variantCore := strings.Join([]string{
			parts[0],
			mixHexCase(rng, parts[1]),
			parts[2],
			mixHexCase(rng, parts[3]),
			mixHexCase(rng, parts[4]),
		}, ":")
		variant := randomWhitespace(rng) + variantCore + randomWhitespace(rng)

		vTok := replaytoken.Parse(variant, strictOpts)
		if vTok.Status != replaytoken.StatusValid {
			t.Fatalf("seed=(%#x,%#x) trial=%d: variant parse failed: status=%v reason=%q raw=%q",
				seed1, seed2, trial, vTok.Status, vTok.Reason, variant)
		}
		if vTok.Raw != variantCore ||
			vTok.Canonical != canonical ||
			vTok.PropHash != propHash ||
			vTok.SchemaHash != schemaHash ||
			vTok.Count != len(vals) ||
			!slices.Equal(vTok.Values, vals) {
			t.Fatalf("seed=(%#x,%#x) trial=%d: variant decode mismatch: got %+v, want canonical=%q",
				seed1, seed2, trial, vTok, canonical)
		}

		// Idempotence: Parse(tok.Canonical, opts) == Parse(canonical, opts).
		idem := replaytoken.Parse(vTok.Canonical, strictOpts)
		if idem.Status != replaytoken.StatusValid ||
			idem.Canonical != vTok.Canonical ||
			idem.Raw != vTok.Canonical ||
			idem.PropHash != vTok.PropHash ||
			idem.SchemaHash != vTok.SchemaHash ||
			idem.Count != vTok.Count ||
			!slices.Equal(idem.Values, vTok.Values) {
			t.Fatalf("seed=(%#x,%#x) trial=%d: Parse(Canonical) not idempotent: %+v vs %+v",
				seed1, seed2, trial, idem, vTok)
		}

		// 4. StrictHexLen enforcement on non-8-hex propHash and non-16-hex schemaHash.
		altPropHex := fmt.Sprintf("%x", propHash)
		if len(altPropHex) == 8 {
			altPropHex = "0" + altPropHex // 9 hex chars, still parses as uint32
		}
		altSchemaHex := fmt.Sprintf("%x", schemaHash)
		if len(altSchemaHex) == 16 {
			altSchemaHex = "0" + altSchemaHex // 17 hex chars, still parses as uint64
		}
		for _, nonStrictTok := range []string{
			strings.Join([]string{"v1", altPropHex, parts[2], parts[3], parts[4]}, ":"),
			strings.Join([]string{"v1", parts[1], parts[2], altSchemaHex, parts[4]}, ":"),
			strings.Join([]string{"v1", altPropHex, parts[2], altSchemaHex, parts[4]}, ":"),
		} {
			gotStrict := replaytoken.Parse(nonStrictTok, replaytoken.ParseOptions{StrictHexLen: true, DecodeValues: true})
			if gotStrict.Status != replaytoken.StatusCorruptV1 {
				t.Fatalf("seed=(%#x,%#x) trial=%d: StrictHexLen=true accepted %q with status=%v",
					seed1, seed2, trial, nonStrictTok, gotStrict.Status)
			}
			gotRelaxed := replaytoken.Parse(nonStrictTok, replaytoken.ParseOptions{StrictHexLen: false, DecodeValues: true})
			if gotRelaxed.Status != replaytoken.StatusValid ||
				gotRelaxed.Canonical != canonical ||
				!slices.Equal(gotRelaxed.Values, vals) {
				t.Fatalf("seed=(%#x,%#x) trial=%d: StrictHexLen=false failed on %q: %+v",
					seed1, seed2, trial, nonStrictTok, gotRelaxed)
			}
		}

		// 5. MaxChoices boundary: StatusTooManyChoices iff MaxChoices > 0 && Count > MaxChoices.
		for _, unlimited := range []int{0, -1} {
			res := replaytoken.Parse(canonical, replaytoken.ParseOptions{MaxChoices: unlimited, StrictHexLen: true})
			if res.Status != replaytoken.StatusValid {
				t.Fatalf("seed=(%#x,%#x) trial=%d: MaxChoices=%d rejected valid token (count=%d): status=%v",
					seed1, seed2, trial, unlimited, len(vals), res.Status)
			}
		}
		if len(vals) > 0 {
			atLimit := replaytoken.Parse(canonical, replaytoken.ParseOptions{MaxChoices: len(vals), StrictHexLen: true, DecodeValues: true})
			if atLimit.Status != replaytoken.StatusValid || !slices.Equal(atLimit.Values, vals) {
				t.Fatalf("seed=(%#x,%#x) trial=%d: exact MaxChoices=%d failed: %+v",
					seed1, seed2, trial, len(vals), atLimit)
			}
		}
		if len(vals) >= 2 {
			for _, limit := range []int{len(vals) - 1, 1 + rng.IntN(len(vals)-1)} {
				over := replaytoken.Parse(canonical, replaytoken.ParseOptions{MaxChoices: limit, StrictHexLen: true, DecodeValues: true})
				if over.Status != replaytoken.StatusTooManyChoices {
					t.Fatalf("seed=(%#x,%#x) trial=%d: count=%d MaxChoices=%d got status=%v, want StatusTooManyChoices",
						seed1, seed2, trial, len(vals), limit, over.Status)
				}
				if over.Reason == "" {
					t.Fatalf("seed=(%#x,%#x) trial=%d: StatusTooManyChoices has empty Reason", seed1, seed2, trial)
				}
			}
		}
	}
}

func TestReplayTokenMutationAndClassificationPBT(t *testing.T) {
	const (
		seed1  uint64 = 0x243f6a8885a308d3
		seed2  uint64 = 0x13198a2e03707344
		trials        = 1000
	)
	rng := rand.New(rand.NewPCG(seed1, seed2))

	assertClassificationInvariants := func(trial int, raw string, opts replaytoken.ParseOptions, tok replaytoken.Token) {
		t.Helper()
		trimmed := strings.TrimSpace(raw)
		switch tok.Status {
		case replaytoken.StatusValid:
			if !strings.HasPrefix(trimmed, "v1:") {
				t.Fatalf("seed=(%#x,%#x) trial=%d: StatusValid without v1: prefix: raw=%q", seed1, seed2, trial, raw)
			}
			if tok.Version != "v1" || len(tok.PropHashHex) != 8 || len(tok.SchemaHashHex) != 16 || tok.Count < 0 || tok.Canonical == "" {
				t.Fatalf("seed=(%#x,%#x) trial=%d: invalid metadata on StatusValid: %+v", seed1, seed2, trial, tok)
			}
			if opts.MaxChoices > 0 && tok.Count > opts.MaxChoices {
				t.Fatalf("seed=(%#x,%#x) trial=%d: StatusValid exceeded MaxChoices (%d > %d)", seed1, seed2, trial, tok.Count, opts.MaxChoices)
			}
			if opts.DecodeValues && len(tok.Values) != tok.Count {
				t.Fatalf("seed=(%#x,%#x) trial=%d: len(Values)=%d != Count=%d", seed1, seed2, trial, len(tok.Values), tok.Count)
			}
			if !opts.DecodeValues && tok.Values != nil {
				t.Fatalf("seed=(%#x,%#x) trial=%d: DecodeValues=false populated Values", seed1, seed2, trial)
			}
			re := replaytoken.Parse(tok.Canonical, replaytoken.ParseOptions{StrictHexLen: true, DecodeValues: true})
			if re.Status != replaytoken.StatusValid || re.Canonical != tok.Canonical {
				t.Fatalf("seed=(%#x,%#x) trial=%d: Canonical %q failed strict re-parse: %+v", seed1, seed2, trial, tok.Canonical, re)
			}
		case replaytoken.StatusCorruptV1:
			if !strings.HasPrefix(trimmed, "v1:") || tok.Reason == "" {
				t.Fatalf("seed=(%#x,%#x) trial=%d: StatusCorruptV1 invariant broken for raw=%q: %+v", seed1, seed2, trial, raw, tok)
			}
		case replaytoken.StatusTooManyChoices:
			if !strings.HasPrefix(trimmed, "v1:") || opts.MaxChoices <= 0 || tok.Reason == "" {
				t.Fatalf("seed=(%#x,%#x) trial=%d: StatusTooManyChoices invariant broken (opts=%+v) for raw=%q: %+v",
					seed1, seed2, trial, opts, raw, tok)
			}
		case replaytoken.StatusUnknownVersion:
			if tok.Version == "" || tok.Version == "v1" || tok.Reason == "" {
				t.Fatalf("seed=(%#x,%#x) trial=%d: StatusUnknownVersion invariant broken for raw=%q: %+v", seed1, seed2, trial, raw, tok)
			}
		case replaytoken.StatusForeign:
			if strings.HasPrefix(trimmed, "v1:") || tok.Reason == "" {
				t.Fatalf("seed=(%#x,%#x) trial=%d: StatusForeign invariant broken for raw=%q: %+v", seed1, seed2, trial, raw, tok)
			}
		default:
			t.Fatalf("seed=(%#x,%#x) trial=%d: unexpected Status=%v for raw=%q", seed1, seed2, trial, tok.Status, raw)
		}
	}

	// Part A: Structured v1 corruptions that MUST classify as StatusCorruptV1.
	for trial := range trials {
		propHash := randomPropHash(rng)
		schemaHash := randomSchemaHash(rng)
		vals := randomValues(rng)
		canonical := encodeCanonicalV1(propHash, schemaHash, vals)
		parts := strings.Split(canonical, ":")

		var mutated string
		mutKind := trial % 12
		switch mutKind {
		case 0: // drop a colon
			idx := rng.IntN(4)
			mutated = strings.Join(parts[:idx+1], ":") + strings.Join(parts[idx+1:], "")
			if !strings.HasPrefix(mutated, "v1:") {
				// Dropping colon 0 turns "v1:..." into "v1..." (Foreign); drop colon 1 instead.
				mutated = parts[0] + ":" + parts[1] + parts[2] + ":" + parts[3] + ":" + parts[4]
			}
		case 1: // add an extra colon
			mutated = canonical + ":" + fmt.Sprintf("%02x", rng.IntN(256))
		case 2: // bad propHash (invalid hex or uint32 overflow)
			badProps := []string{"", "zzzzzzzz", "100000000", "-0000001", "0000_000"}
			mutated = strings.Join([]string{"v1", badProps[rng.IntN(len(badProps))], parts[2], parts[3], parts[4]}, ":")
		case 3: // invalid or negative count
			badCounts := []string{"", "-1", "-42", "abc", "12x", "99999999999999999999999999"}
			mutated = strings.Join([]string{"v1", parts[1], badCounts[rng.IntN(len(badCounts))], parts[3], parts[4]}, ":")
		case 4: // wrong count (+1 or -1)
			wrong := len(vals) + 1
			if len(vals) > 0 && rng.IntN(2) == 1 {
				wrong = len(vals) - 1
			}
			mutated = strings.Join([]string{"v1", parts[1], strconv.Itoa(wrong), parts[3], parts[4]}, ":")
		case 5: // bad schemaHash (invalid hex or uint64 overflow)
			badSchemas := []string{"", "0123456789abcdeg", "10000000000000000", "-000000000000001"}
			mutated = strings.Join([]string{"v1", parts[1], parts[2], badSchemas[rng.IntN(len(badSchemas))], parts[4]}, ":")
		case 6: // trailing payload bytes
			mutated = strings.Join([]string{"v1", parts[1], parts[2], parts[3], parts[4] + "00"}, ":")
		case 7: // truncated payload
			if len(parts[4]) > 0 {
				cut := rng.IntN(len(parts[4]))
				mutated = strings.Join([]string{"v1", parts[1], parts[2], parts[3], parts[4][:cut]}, ":")
			} else {
				mutated = strings.Join([]string{"v1", parts[1], "1", parts[3], ""}, ":")
			}
		case 8: // odd-length or non-hex payload
			badPayloads := []string{"a", "zz", "0g", parts[4] + "f"}
			cnt := parts[2]
			if len(vals) == 0 {
				cnt = "1"
			}
			mutated = strings.Join([]string{"v1", parts[1], cnt, parts[3], badPayloads[rng.IntN(len(badPayloads))]}, ":")
		case 9: // overflowing 10-byte uvarint (10th byte >= 0x02, passes maxHexLen and hits binary.Uvarint n < 0)
			mutated = strings.Join([]string{"v1", parts[1], "1", parts[3], "80808080808080808002"}, ":")
		case 10: // overflowing 11-byte uvarint (hits maxHexLen guard)
			mutated = strings.Join([]string{"v1", parts[1], "1", parts[3], "8080808080808080808001"}, ":")
		default: // unterminated uvarint (continuation bit set on final byte -> binary.Uvarint n == 0)
			mutated = strings.Join([]string{"v1", parts[1], "1", parts[3], "80"}, ":")
		}

		for _, strict := range []bool{false, true} {
			opts := replaytoken.ParseOptions{StrictHexLen: strict, DecodeValues: rng.IntN(2) == 1}
			tok := replaytoken.Parse(mutated, opts)
			if tok.Status != replaytoken.StatusCorruptV1 {
				t.Fatalf("seed=(%#x,%#x) trial=%d mutKind=%d strict=%v: got status=%v (reason=%q), want StatusCorruptV1; raw=%q",
					seed1, seed2, trial, mutKind, strict, tok.Status, tok.Reason, mutated)
			}
			assertClassificationInvariants(trial, mutated, opts, tok)
		}
	}

	// Part B: Unknown version prefixes (v0, v01, v2..v99, v100..v9999) MUST classify as StatusUnknownVersion.
	for trial := range 400 {
		var ver string
		switch rng.IntN(5) {
		case 0:
			ver = "v0"
		case 1:
			ver = "v01"
		case 2:
			ver = fmt.Sprintf("v%d", 2+rng.IntN(98)) // v2..v99
		case 3:
			ver = fmt.Sprintf("v%d", 100+rng.IntN(9900))
		default:
			ver = fmt.Sprintf("v%02d", 2+rng.IntN(98))
		}
		suffix := fmt.Sprintf("%08x:%d:%016x:00", rng.Uint32(), rng.IntN(10), rng.Uint64())
		raw := randomWhitespace(rng) + ver + ":" + suffix + randomWhitespace(rng)
		opts := replaytoken.ParseOptions{
			MaxChoices:   rng.IntN(5),
			StrictHexLen: rng.IntN(2) == 1,
			DecodeValues: rng.IntN(2) == 1,
		}
		tok := replaytoken.Parse(raw, opts)
		if tok.Status != replaytoken.StatusUnknownVersion || tok.Version != ver {
			t.Fatalf("seed=(%#x,%#x) trial=%d: unknown version %q got status=%v version=%q, want StatusUnknownVersion",
				seed1, seed2, trial, raw, tok.Status, tok.Version)
		}
		assertClassificationInvariants(trial, raw, opts, tok)
	}

	// Part C: Foreign strings (empty, whitespace, non-v<digits>: prefixes) MUST classify as StatusForeign.
	foreignSamples := []string{
		"",
		"   \t\r\n  ",
		"v1",
		"v2",
		"V1:00000000:0:0000000000000000:",
		"v:00000000:0:0000000000000000:",
		"v1a:00000000:0:0000000000000000:",
		"v-1:00000000:0:0000000000000000:",
		"not a token at all",
		"{\"json\": true}",
		"// comment line",
	}
	for trial, raw := range foreignSamples {
		opts := replaytoken.ParseOptions{StrictHexLen: true, DecodeValues: true, MaxChoices: 100}
		tok := replaytoken.Parse(raw, opts)
		if tok.Status != replaytoken.StatusForeign {
			t.Fatalf("foreign sample %d (%q): got status=%v, want StatusForeign", trial, raw, tok.Status)
		}
		assertClassificationInvariants(trial, raw, opts, tok)
	}

	// Part D: Arbitrary random byte/string fuzzing & random byte-level mutations -> zero panics + invariants.
	const alphabet = "0123456789abcdefABCDEFvV:-+ \t\n\r\x00xyz"
	for trial := range trials {
		var raw string
		switch rng.IntN(3) {
		case 0: // Random byte-level mutation of a valid v1 token
			base := []byte(encodeCanonicalV1(randomPropHash(rng), randomSchemaHash(rng), randomValues(rng)))
			nOps := 1 + rng.IntN(4)
			for range nOps {
				if len(base) == 0 {
					break
				}
				pos := rng.IntN(len(base))
				switch rng.IntN(4) {
				case 0: // truncate
					base = base[:pos]
				case 1: // flip byte
					base[pos] ^= byte(1 + rng.IntN(255))
				case 2: // delete byte
					base = slices.Delete(base, pos, pos+1)
				default: // insert byte
					base = slices.Insert(base, pos, byte(rng.IntN(256)))
				}
			}
			raw = string(base)
		case 1: // Structured alphabet string (high hit rate on near-valid tokens)
			n := rng.IntN(64)
			b := make([]byte, n)
			for i := range b {
				b[i] = alphabet[rng.IntN(len(alphabet))]
			}
			raw = string(b)
		default: // Arbitrary raw bytes
			n := rng.IntN(64)
			b := make([]byte, n)
			for i := range b {
				b[i] = byte(rng.IntN(256))
			}
			raw = string(b)
		}

		opts := replaytoken.ParseOptions{
			MaxChoices:   []int{0, 1, 5, 32}[rng.IntN(4)],
			StrictHexLen: rng.IntN(2) == 1,
			DecodeValues: rng.IntN(2) == 1,
		}
		tok := replaytoken.Parse(raw, opts)
		assertClassificationInvariants(trial, raw, opts, tok)
	}
}
