package gen

import (
	"testing"
	"unicode"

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
