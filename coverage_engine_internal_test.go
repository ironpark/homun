package homun

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/ironpark/homun/internal/injectrt"
	"github.com/ironpark/homun/internal/tape"
)

func encodeTestCovCounters(t *testing.T, flavor uint8, bigEndian bool, segments [][]struct {
	pkgID    uint32
	funcID   uint32
	counters []uint32
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	// 32-byte CounterFileHeader (always LittleEndian; BigEndian flag applies to CtrRaw payload only).
	var hdr [32]byte
	copy(hdr[0:4], []byte{0x00, 'c', 'w', 'm'})
	binary.LittleEndian.PutUint32(hdr[4:8], 1)
	hdr[24] = flavor
	if bigEndian {
		hdr[25] = 1
	}
	buf.Write(hdr[:])

	var ctrOrder binary.ByteOrder = binary.LittleEndian
	if bigEndian {
		ctrOrder = binary.BigEndian
	}
	writeVal := func(v uint32) {
		if flavor == 1 {
			var b [4]byte
			ctrOrder.PutUint32(b[:], v)
			buf.Write(b[:])
			return
		}
		for {
			b := byte(v & 0x7f)
			v >>= 7
			if v != 0 {
				b |= 0x80
			}
			buf.WriteByte(b)
			if v == 0 {
				break
			}
		}
	}

	for segIdx, funcs := range segments {
		// 16-byte CounterSegmentHeader (always LittleEndian).
		var sh [16]byte
		binary.LittleEndian.PutUint64(sh[0:8], uint64(len(funcs)))
		binary.LittleEndian.PutUint32(sh[8:12], 3)  // StrTabLen = 3
		binary.LittleEndian.PutUint32(sh[12:16], 2) // ArgsLen = 2 (total 5 -> needs 3 bytes pad to 4-byte boundary)
		buf.Write(sh[:])
		buf.Write([]byte{1, 2, 3, 4, 5, 0, 0, 0})

		for _, fn := range funcs {
			writeVal(uint32(len(fn.counters)))
			writeVal(fn.pkgID)
			writeVal(fn.funcID)
			for _, c := range fn.counters {
				writeVal(c)
			}
		}

		// 16-byte per-segment CounterFileFooter (always LittleEndian, immediately after counters).
		var ftr [16]byte
		copy(ftr[0:4], []byte{0x00, 'c', 'w', 'm'})
		binary.LittleEndian.PutUint32(ftr[8:12], uint32(segIdx+1))
		buf.Write(ftr[:])
	}
	return buf.Bytes()
}

func TestParseCovCounters_FormatsAndBounds(t *testing.T) {
	segs := [][]struct {
		pkgID    uint32
		funcID   uint32
		counters []uint32
	}{
		{
			{pkgID: 1, funcID: 2, counters: []uint32{0, 5, 300}},
		},
		{
			{pkgID: 3, funcID: 4, counters: []uint32{7, 0}},
		},
	}

	for _, tc := range []struct {
		name      string
		flavor    uint8
		bigEndian bool
	}{
		{"raw_le", 1, false},
		{"raw_be", 1, true},
		{"uleb128", 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := encodeTestCovCounters(t, tc.flavor, tc.bigEndian, segs)
			got := make(map[covBlockKey]uint32)
			if !parseCovCounters(data, func(k covBlockKey, val uint32) {
				got[k] = val
			}) {
				t.Fatalf("parseCovCounters failed on valid %s multi-segment stream", tc.name)
			}
			want := map[covBlockKey]uint32{
				{pkgID: 1, funcID: 2, block: 1}: 5,
				{pkgID: 1, funcID: 2, block: 2}: 300,
				{pkgID: 3, funcID: 4, block: 0}: 7,
			}
			if len(got) != len(want) {
				t.Fatalf("got %v, want %v", got, want)
			}
			for k, v := range want {
				if got[k] != v {
					t.Fatalf("got[%+v]=%d, want %d", k, got[k], v)
				}
			}
		})
	}

	// Reject truncated, wrong magic, and 5th-byte ULEB128 overflow (> 0x0f).
	if parseCovCounters([]byte("short"), func(covBlockKey, uint32) {}) {
		t.Fatalf("expected short slice to fail")
	}
	badULEB := []byte{0x80, 0x80, 0x80, 0x80, 0x10}
	if _, _, ok := readCovUint32(badULEB, 0, uint64(len(badULEB)), 2, binary.LittleEndian); ok {
		t.Fatalf("expected 5th-byte ULEB128 overflow (0x10) to be rejected")
	}
	maxULEB := []byte{0xff, 0xff, 0xff, 0xff, 0x0f}
	if v, next, ok := readCovUint32(maxULEB, 0, uint64(len(maxULEB)), 2, binary.LittleEndian); !ok || v != 0xffffffff || next != 5 {
		t.Fatalf("expected max uint32 ULEB128 to parse, got (%x, %d, %v)", v, next, ok)
	}
}

func TestCoverageEngine_FullCorpusEvictionPreservesBreakthroughAndHotIdx(t *testing.T) {
	ce := newCoverageEngine(42, 300, 1000)
	ce.runtimeKind = covRuntimeNone // isolate structural + label corpus behavior

	// Fill all 128 corpus slots with distinct low-novelty schemas.
	for i := range covMaxCorpusSize {
		ch := []tape.Choice{{Value: uint64(i % 10), Max: uint64(10 + i)}}
		out := runOutcome{
			choices:   ch,
			canonical: []uint64{ch[0].Value},
		}
		ce.observePass(out, false, -1)
	}
	if len(ce.corpus) != covMaxCorpusSize {
		t.Fatalf("expected full corpus (%d), got %d", covMaxCorpusSize, len(ce.corpus))
	}

	// Breakthrough (brand-new label) MUST NOT be dropped despite full corpus.
	btChoices := []tape.Choice{{Value: 7, Max: 999}}
	btOut := runOutcome{
		choices:   btChoices,
		canonical: []uint64{7},
		payload:   runPayload{labels: map[string]int{"deep_breakthrough": 1}},
	}
	ce.observePass(btOut, false, -1)
	if ce.hotIdx < 0 || ce.hotRemaining != covHotFocusBudget {
		t.Fatalf("expected breakthrough to claim hotIdx with full budget, got hotIdx=%d rem=%d", ce.hotIdx, ce.hotRemaining)
	}
	hotSlot := ce.hotIdx
	hotBorn := ce.corpus[hotSlot].born

	// Subsequent non-breakthrough schema discoveries MUST NOT evict the active hotIdx!
	for i := range 20 {
		ch := []tape.Choice{{Value: 1, Max: uint64(2000 + i)}}
		ce.observePass(runOutcome{
			choices:   ch,
			canonical: []uint64{1},
			payload:   runPayload{labels: map[string]int{fmt.Sprintf("combo_%d", i%1): 0}},
		}, false, -1)
	}
	if ce.hotIdx != hotSlot || ce.corpus[hotSlot].born != hotBorn {
		t.Fatalf("non-breakthrough eviction clobbered active hotIdx slot %d", hotSlot)
	}
}

func TestCovCounterTable_LazyMidSlabInsertionAndOverflow(t *testing.T) {
	var tb covCounterTable
	// Baseline: pkg 0 func 0 block 0 = 2, pkg 0 func 2 block 0 = 5 (func 1 not yet executed).
	tb.setBaseline(covBlockKey{pkgID: 0, funcID: 0, block: 0}, 2)
	tb.setBaseline(covBlockKey{pkgID: 0, funcID: 2, block: 0}, 5)

	// New function (func 1) executes for the first time mid-slab; func 2 stays at 5 (no fake delta!).
	nc0, nb0 := tb.observe(covBlockKey{pkgID: 0, funcID: 0, block: 0}, 2)
	nc1, nb1 := tb.observe(covBlockKey{pkgID: 0, funcID: 1, block: 0}, 1)
	nc2, nb2 := tb.observe(covBlockKey{pkgID: 0, funcID: 2, block: 0}, 5)
	if nc0 != 0 || nb0 != 0 {
		t.Fatalf("func 0 unchanged should produce (0,0), got (%d,%d)", nc0, nb0)
	}
	if nc1 != 1 || nb1 != 0 {
		t.Fatalf("newly executed func 1 should produce (1,0), got (%d,%d)", nc1, nb1)
	}
	if nc2 != 0 || nb2 != 0 {
		t.Fatalf("func 2 unchanged after mid-slab insertion should produce (0,0), got (%d,%d)", nc2, nb2)
	}

	// Next iteration: func 1 runs 4 times (delta=4, bucket 4..7 is new vs initial bucket 1).
	nc1b, nb1b := tb.observe(covBlockKey{pkgID: 0, funcID: 1, block: 0}, 5)
	if nc1b != 0 || nb1b != 1 {
		t.Fatalf("expected new AFL bucket (0,1), got (%d,%d)", nc1b, nb1b)
	}

	// Overflow key initialized via setBaseline then observed MUST NOT panic on nil overflowBuckets.
	bigKey := covBlockKey{pkgID: maxCovTablePkgID + 10, funcID: 1, block: 0}
	tb.setBaseline(bigKey, 2)
	ncO, nbO := tb.observe(bigKey, 5)
	if ncO != 0 || nbO != 1 {
		t.Fatalf("expected overflow delta bucket (0,1), got (%d,%d)", ncO, nbO)
	}
	bigKeyNew := covBlockKey{pkgID: maxCovTablePkgID + 11, funcID: 1, block: 0}
	ncO2, nbO2 := tb.observe(bigKeyNew, 3)
	if ncO2 != 1 || nbO2 != 0 {
		t.Fatalf("expected overflow first hit (1,0), got (%d,%d)", ncO2, nbO2)
	}
}

func TestCoverageEngine_NoisyNoveltyDoesNotStarveSplicing(t *testing.T) {
	ce := newCoverageEngine(99, 500, 1000)
	ce.runtimeKind = covRuntimeNone

	// Simulate a noisy HashModel emitting unique hashes on every iteration past the low-card cutoff.
	for i := range 200 {
		ch := []tape.Choice{{Value: uint64(i % 7), Max: 10}, {Value: uint64((i * 3) % 11), Max: 20}}
		out := runOutcome{
			choices:   ch,
			canonical: []uint64{ch[0].Value, ch[1].Value},
			payload:   runPayload{novelty: []noveltyObs{{kind: "stateful:state", hash: uint64(i + 1)}}},
		}
		ce.observePass(out, i >= 20, 0)
		// Drain hot focus periodically by proposing so we verify hotIdx is not hijacked forever.
		if i >= 80 {
			_, _, _ = ce.propose()
		}
	}
	// Once cardinality exceeds covNoveltyLowCardCutoff (64), hotIdx must not reset on every observation,
	// allowing selections to rise and SpliceTape / tournament selection to engage.
	if ce.hotRemaining == covHotFocusBudget {
		// Run a few more noisy observations while hotRemaining > 0 and ensure it does NOT reset.
		ce.hotRemaining = 5
		ce.observePass(runOutcome{
			choices:   []tape.Choice{{Value: 1, Max: 10}},
			canonical: []uint64{1},
			payload:   runPayload{novelty: []noveltyObs{{kind: "stateful:state", hash: 999999}}},
		}, true, 0)
		if ce.hotRemaining != 5 {
			t.Fatalf("noisy high-cardinality novelty hijacked active hotRemaining: got %d, want 5", ce.hotRemaining)
		}
	}
}

func TestCoverageEngine_OverlayCounters(t *testing.T) {
	prev := injectrt.GetOverlayCovHooks()
	t.Cleanup(func() { injectrt.RegisterOverlayCovHooks(prev) })

	counts := make(map[uint32]uint32)
	active := true
	injectrt.RegisterOverlayCovHooks(&injectrt.OverlayCovHooks{
		Active: func() bool { return active },
		Snapshot: func(visit func(siteID uint32, count uint32)) {
			for k, v := range counts {
				if v > 0 {
					visit(k, v)
				}
			}
		},
	})

	ce := newCoverageEngine(42, 100, 1000)
	if ce.runtimeKind != covRuntimeOverlayCounters || ce.coverMode != "overlay" {
		t.Fatalf("expected overlay counter backend, got kind=%d mode=%q", ce.runtimeKind, ce.coverMode)
	}

	// Iteration 1 hits site 7 once -> new code block.
	ce.beginIteration()
	counts[7] = 1
	ce.observePass(runOutcome{
		choices:   []tape.Choice{{Value: 1, Max: 10}},
		canonical: []uint64{1},
	}, false, -1)
	if ce.discoveredCov != 1 || ce.hotRemaining != covHotFocusBudget {
		t.Fatalf("expected 1 new block and hot focus, got cov=%d hot=%d", ce.discoveredCov, ce.hotRemaining)
	}

	// Iteration 2 hits site 7 four times (delta=4 -> new AFL bucket bit).
	ce.beginIteration()
	counts[7] = 5
	ce.observePass(runOutcome{
		choices:   []tape.Choice{{Value: 2, Max: 10}},
		canonical: []uint64{2},
	}, true, 0)
	if ce.discoveredBkts != 1 {
		t.Fatalf("expected 1 new AFL bucket, got %d", ce.discoveredBkts)
	}
	if sum := ce.formatSummary(); sum == "" || !bytes.Contains([]byte(sum), []byte("mode=overlay")) {
		t.Fatalf("expected summary to report mode=overlay, got %q", sum)
	}
}

func TestCoverageEngine_OverlayEdgesAndCmpLogCracksMagicAndString(t *testing.T) {
	prev := injectrt.GetOverlayCovHooks()
	t.Cleanup(func() { injectrt.RegisterOverlayCovHooks(prev) })

	blocks := make(map[uint32]uint32)
	edges := make(map[uint32]uint32)
	var iterCmp []injectrt.CmpLogEntry
	active := true
	injectrt.RegisterOverlayCovHooks(&injectrt.OverlayCovHooks{
		Active: func() bool { return active },
		Snapshot: func(visit func(siteID uint32, count uint32)) {
			for k, v := range blocks {
				if v > 0 {
					visit(k, v)
				}
			}
		},
		SnapshotEdges: func(visit func(edgeID uint32, count uint32)) {
			for k, v := range edges {
				if v > 0 {
					visit(k, v)
				}
			}
		},
		BeginIter: func() {
			iterCmp = iterCmp[:0]
		},
		DrainCmpLog: func() []injectrt.CmpLogEntry {
			out := append([]injectrt.CmpLogEntry(nil), iterCmp...)
			iterCmp = iterCmp[:0]
			return out
		},
	})

	// Test 1: Directed edge discovery + CmpLog closeness progress + summary formatting.
	ce := newCoverageEngine(42, 100, 1000)
	ce.beginIteration()
	blocks[1]++
	edges[99]++
	iterCmp = append(iterCmp, injectrt.CmpLogEntry{
		SiteID: 500,
		Kind:   injectrt.CmpUnsigned,
		Op:     injectrt.CmpOpEq,
		A:      10,
		B:      1_000_000,
	})
	ce.observePass(runOutcome{
		choices:   []tape.Choice{{Value: 10, Max: 10_000_000}},
		canonical: []uint64{10},
	}, false, -1)
	if ce.discoveredEdges != 1 {
		t.Fatalf("expected discoveredEdges=1, got %d", ce.discoveredEdges)
	}

	// Closer comparison observation improves bestCmpDist[500] and increments discoveredCmp.
	ce.beginIteration()
	iterCmp = append(iterCmp, injectrt.CmpLogEntry{
		SiteID: 500,
		Kind:   injectrt.CmpUnsigned,
		Op:     injectrt.CmpOpEq,
		A:      999_000,
		B:      1_000_000,
	})
	ce.observePass(runOutcome{
		choices:   []tape.Choice{{Value: 999_000, Max: 10_000_000}},
		canonical: []uint64{999_000},
	}, true, 0)
	if ce.discoveredCmp != 1 {
		t.Fatalf("expected discoveredCmp=1, got %d", ce.discoveredCmp)
	}
	if sum := ce.formatSummary(); !bytes.Contains([]byte(sum), []byte("edges=+1")) || !bytes.Contains([]byte(sum), []byte("cmp=+1")) {
		t.Fatalf("expected summary to report edges=+1 and cmp=+1, got %q", sum)
	}

	// Test 2: Full Check loop cracks a 1-in-1,000,000 integer + 12-char ASCII string in <= 120 checks.
	blocks = make(map[uint32]uint32)
	edges = make(map[uint32]uint32)
	const asciiAlphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 !\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~\t\n"
	asciiGen := Custom(func(s *Source) string {
		var buf []byte
		s.Repeat(0, 32, func(int) bool {
			buf = append(buf, asciiAlphabet[s.DrawUint64(uint64(len(asciiAlphabet)-1))])
			return true
		})
		return string(buf)
	})
	intGen := Custom(func(s *Source) uint64 {
		return s.DrawUint64(1_000_000)
	})

	cracked := false
	cfg := resolveConfig([]Option{WithSeed(7), WithChecks(120), WithWorkers(1), WithNoCache(), WithCoverageGuided()}, false)
	execRes, _ := executeCheckWithFactory(t, "cmplog_crack_test", t.Name(), cfg, func(ht *T) {
		blocks[10]++
		n := ht.Draw("n", intGen)
		tag := ht.Draw("tag", asciiGen)
		iterCmp = append(iterCmp, injectrt.CmpLogEntry{
			SiteID: 1001,
			Kind:   injectrt.CmpUnsigned,
			Op:     injectrt.CmpOpEq,
			A:      n,
			B:      742_913,
		})
		if n == 742_913 {
			blocks[11]++
			edges[1011]++
			iterCmp = append(iterCmp, injectrt.CmpLogEntry{
				SiteID: 1002,
				Kind:   injectrt.CmpString,
				Op:     injectrt.CmpOpEq,
				StrA:   tag,
				StrB:   "HOMUN_MAGIC!",
			})
			if tag == "HOMUN_MAGIC!" {
				cracked = true
				ht.Fatal("cracked both magic int and 12-char string")
			}
		}
	}, nil)
	if !cracked || execRes.passed {
		t.Fatalf("expected CmpLog coverage engine to crack magic int + 12-char string within 120 checks (cracked=%v passed=%v)", cracked, execRes.passed)
	}
}
