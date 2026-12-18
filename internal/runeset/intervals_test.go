package runeset

import "testing"

func TestValidRangeSurrogateSplitAndLookup(t *testing.T) {
	if IsValidScalar(0xD800) || IsValidScalar(0xDFFF) || IsValidScalar(-1) || IsValidScalar(0x110000) {
		t.Fatal("invalid scalars accepted")
	}
	if !IsValidScalar('a') || !IsValidScalar(0xD7FF) || !IsValidScalar(0xE000) {
		t.Fatal("valid scalars rejected")
	}

	var ivs []Interval
	ivs = AppendValidRange(ivs, 0xD7FE, 0xE001)
	if len(ivs) != 2 || ivs[0].Lo != 0xD7FE || ivs[0].Hi != 0xD7FF || ivs[1].Lo != 0xE000 || ivs[1].Hi != 0xE001 {
		t.Fatalf("unexpected surrogate split: %+v", ivs)
	}
	total := BuildCumulative(ivs)
	if total != 4 {
		t.Fatalf("total = %d, want 4", total)
	}
	want := []rune{0xD7FE, 0xD7FF, 0xE000, 0xE001}
	for i, w := range want {
		if got := At(ivs, uint64(i)); got != w {
			t.Fatalf("At(%d) = %#x, want %#x", i, got, w)
		}
	}
}
