package homun

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"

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
