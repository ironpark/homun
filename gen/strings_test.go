package gen

import (
	"slices"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/homun"
)

func TestRuneFromLargeStrideNoWraparound(t *testing.T) {
	cases := []struct {
		name  string
		table *unicode.RangeTable
		want  rune
	}{
		{
			name: "R32_large_stride",
			table: &unicode.RangeTable{
				R32: []unicode.Range32{{Lo: 0x10000, Hi: 0x10010, Stride: 0xFFFFFFFE}},
			},
			want: 0x10000,
		},
		{
			name: "R16_large_stride",
			table: &unicode.RangeTable{
				R16: []unicode.Range16{{Lo: 0x0100, Hi: 0x0110, Stride: 0xFFFE}},
			},
			want: 0x0100,
		},
		{
			name: "R16_max_stride",
			table: &unicode.RangeTable{
				R16: []unicode.Range16{{Lo: 0xFF00, Hi: 0xFF10, Stride: 0xFFFF}},
			},
			want: 0xFF00,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := RuneFrom(nil, tc.table)
			homun.Check(t, func(ht *homun.T) {
				got := ht.Draw("r", g)
				if got != tc.want {
					ht.Fatalf("got rune %#x, want %#x", got, tc.want)
				}
			}, homun.WithChecks(50), homun.WithSeed(42), homun.WithNoCache())
		})
	}
}

func TestRuneFromEdgeCases(t *testing.T) {
	t.Run("nil_rangetable_skipped", func(t *testing.T) {
		tbl := &unicode.RangeTable{
			R16: []unicode.Range16{{Lo: 'b', Hi: 'd', Stride: 1}},
		}
		g := RuneFrom([]rune{'z'}, nil, tbl, nil)
		var got []rune
		res := homun.RunExhaust("runefrom_nil_table", func(et *homun.T) {
			got = append(got, et.Draw("r", g))
		})
		want := []rune{'z', 'b', 'c', 'd'}
		if !res.Passed || !res.Exhausted || !slices.Equal(got, want) {
			t.Fatalf("RuneFrom nil table: res=%+v got=%q want=%q", res, got, want)
		}
	})

	t.Run("R32_above_MaxRune_skipped", func(t *testing.T) {
		tbl := &unicode.RangeTable{
			R32: []unicode.Range32{
				{Lo: uint32(utf8.MaxRune) + 1, Hi: uint32(utf8.MaxRune) + 100, Stride: 1},
				{Lo: 0x10000, Hi: 0x10002, Stride: 1},
			},
		}
		g := RuneFrom(nil, tbl)
		var got []rune
		res := homun.RunExhaust("runefrom_r32_skip_over_max", func(et *homun.T) {
			got = append(got, et.Draw("r", g))
		})
		want := []rune{0x10000, 0x10001, 0x10002}
		if !res.Passed || !res.Exhausted || !slices.Equal(got, want) {
			t.Fatalf("RuneFrom R32 > MaxRune: res=%+v got=%x want=%x", res, got, want)
		}
	})

	t.Run("dedup_explicit_runes_with_tables", func(t *testing.T) {
		// Explicit runes 'c', 'a', duplicate 'c', invalid surrogate 0xD800, plus overlapping tables ['a'..'e'] and ['d'..'f'].
		// Explicit runes must appear first in insertion order, and table ranges must subtract them
		// so every rune in the union appears exactly once (uniform weight 1).
		t1 := &unicode.RangeTable{
			R16: []unicode.Range16{{Lo: 'a', Hi: 'e', Stride: 1}},
		}
		t2 := &unicode.RangeTable{
			R16: []unicode.Range16{{Lo: 'd', Hi: 'f', Stride: 1}},
		}
		g := RuneFrom([]rune{'c', 0xD800, 'a', 'c', -1}, t1, t2)
		var got []rune
		res := homun.RunExhaust("runefrom_dedup", func(et *homun.T) {
			got = append(got, et.Draw("r", g))
		})
		want := []rune{'c', 'a', 'b', 'd', 'e', 'f'}
		if !res.Passed || !res.Exhausted || !slices.Equal(got, want) {
			t.Fatalf("RuneFrom dedup: res=%+v got=%q want=%q", res, got, want)
		}
	})

	t.Run("invalid_range_tables_and_empty_set_panic", func(t *testing.T) {
		cases := []struct {
			name string
			fn   func()
		}{
			{
				name: "R16_stride_0",
				fn: func() {
					RuneFrom(nil, &unicode.RangeTable{R16: []unicode.Range16{{Lo: 'a', Hi: 'z', Stride: 0}}})
				},
			},
			{
				name: "R16_lo_gt_hi",
				fn: func() {
					RuneFrom(nil, &unicode.RangeTable{R16: []unicode.Range16{{Lo: 'z', Hi: 'a', Stride: 1}}})
				},
			},
			{
				name: "R32_stride_0",
				fn: func() {
					RuneFrom(nil, &unicode.RangeTable{R32: []unicode.Range32{{Lo: 0x10000, Hi: 0x10010, Stride: 0}}})
				},
			},
			{
				name: "R32_lo_gt_hi",
				fn: func() {
					RuneFrom(nil, &unicode.RangeTable{R32: []unicode.Range32{{Lo: 0x10010, Hi: 0x10000, Stride: 1}}})
				},
			},
			{
				name: "only_R32_above_MaxRune_empty",
				fn: func() {
					RuneFrom(nil, &unicode.RangeTable{
						R32: []unicode.Range32{{Lo: uint32(utf8.MaxRune) + 1, Hi: uint32(utf8.MaxRune) + 5, Stride: 1}},
					})
				},
			},
			{
				name: "only_nil_tables_empty",
				fn: func() {
					RuneFrom(nil, nil, nil)
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				defer func() {
					if recover() == nil {
						t.Fatalf("%s: expected panic, did not panic", tc.name)
					}
				}()
				tc.fn()
			})
		}
	})
}
