package gen

import (
	"math"
	"testing"
)

func TestDecodeSignedRankBijectionAndNoOverflow(t *testing.T) {
	// Asymmetric [-1, 3] -> 0, 1, -1, 2, 3.
	want := []int64{0, 1, -1, 2, 3}
	for rank, expected := range want {
		if got := decodeSignedRank(-1, 3, uint64(rank)); got != expected {
			t.Fatalf("decodeSignedRank(-1, 3, %d) = %d, want %d", rank, got, expected)
		}
	}

	// Asymmetric [-3, 1] -> 0, 1, -1, -2, -3.
	wantNeg := []int64{0, 1, -1, -2, -3}
	for rank, expected := range wantNeg {
		if got := decodeSignedRank(-3, 1, uint64(rank)); got != expected {
			t.Fatalf("decodeSignedRank(-3, 1, %d) = %d, want %d", rank, got, expected)
		}
	}

	// Full 64-bit [MinInt64, MaxInt64] boundaries without uint64 overflow.
	cases := []struct {
		rank uint64
		want int64
	}{
		{0, 0},
		{1, 1},
		{2, -1},
		{3, 2},
		{4, -2},
		{math.MaxUint64 - 2, math.MaxInt64},
		{math.MaxUint64 - 1, math.MinInt64 + 1},
		{math.MaxUint64, math.MinInt64},
	}
	for _, tc := range cases {
		if got := decodeSignedRank(math.MinInt64, math.MaxInt64, tc.rank); got != tc.want {
			t.Fatalf("decodeSignedRank(MinInt64, MaxInt64, %d) = %d, want %d", tc.rank, got, tc.want)
		}
	}

	// Strictly positive and negative intervals shrink toward 0.
	if got := decodeSignedRank(10, 20, 0); got != 10 {
		t.Fatalf("got %d, want 10", got)
	}
	if got := decodeSignedRank(-20, -10, 0); got != -10 {
		t.Fatalf("got %d, want -10", got)
	}
}
