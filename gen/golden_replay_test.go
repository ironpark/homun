package gen_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

type goldenCase struct {
	name      string
	propID    string
	zeroToken string
	zeroWant  string
	richToken string
	richWant  string
	draw      func(t *homun.T) string
}

type goldenTree struct {
	Val   int
	Left  *goldenTree
	Right *goldenTree
}

func formatGoldenTree(n *goldenTree) string {
	if n == nil {
		return "_"
	}
	if n.Left == nil && n.Right == nil {
		return fmt.Sprintf("L(%d)", n.Val)
	}
	return fmt.Sprintf("N(%d,%s,%s)", n.Val, formatGoldenTree(n.Left), formatGoldenTree(n.Right))
}

func goldenCases() []goldenCase {
	t0 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := time.Date(2025, 12, 31, 23, 59, 59, 0, time.UTC)
	return []goldenCase{
		{
			name:      "bool",
			propID:    "golden:bool",
			zeroToken: "v1:077009f6:1:e8b535e30bb50276:00",
			zeroWant:  "false",
			richToken: "v1:077009f6:1:e8b535e30bb50276:01",
			richWant:  "true",
			draw:      func(t *homun.T) string { return fmt.Sprintf("%v", t.Draw("v", gen.Bool())) },
		},
		{
			name:      "bool_p",
			propID:    "golden:bool_p",
			zeroToken: "v1:0ae130a1:1:e8b535e30bb50276:00",
			zeroWant:  "false",
			richToken: "v1:0ae130a1:1:e8b535e30bb50276:01",
			richWant:  "true",
			draw:      func(t *homun.T) string { return fmt.Sprintf("%v", t.Draw("v", gen.BoolP(0.3))) },
		},
		{
			name:      "int_range_pos",
			propID:    "golden:int_range_pos",
			zeroToken: "v1:4d834ae8:1:8e0a28f8246baf8c:00",
			zeroWant:  "10",
			richToken: "v1:4d834ae8:1:8e0a28f8246baf8c:ea03",
			richWant:  "500",
			draw:      func(t *homun.T) string { return fmt.Sprintf("%d", t.Draw("v", gen.IntRange(10, 1000))) },
		},
		{
			name:      "int_range_neg",
			propID:    "golden:int_range_neg",
			zeroToken: "v1:4181296c:1:8e0a28f8246baf8c:00",
			zeroWant:  "-10",
			richToken: "v1:4181296c:1:8e0a28f8246baf8c:ea03",
			richWant:  "-500",
			draw:      func(t *homun.T) string { return fmt.Sprintf("%d", t.Draw("v", gen.IntRange(-1000, -10))) },
		},
		{
			name:      "int_range_sym_zigzag_neg",
			propID:    "golden:int_range_sym_zigzag",
			zeroToken: "v1:9e7aa1aa:1:dce51f4f79086bce:00",
			zeroWant:  "0",
			richToken: "v1:9e7aa1aa:1:dce51f4f79086bce:14",
			richWant:  "-10",
			draw:      func(t *homun.T) string { return fmt.Sprintf("%d", t.Draw("v", gen.IntRange(-500, 500))) },
		},
		{
			name:      "int_range_asym_zigzag_tail",
			propID:    "golden:int_range_asym_zigzag",
			zeroToken: "v1:85f45ce5:1:a7e887f816b3875f:00",
			zeroWant:  "0",
			richToken: "v1:85f45ce5:1:a7e887f816b3875f:69",
			richWant:  "100",
			draw:      func(t *homun.T) string { return fmt.Sprintf("%d", t.Draw("v", gen.IntRange(-5, 1000))) },
		},
		{
			name:      "uint64",
			propID:    "golden:uint64",
			zeroToken: "v1:c9ecf92c:1:336bd344b8ac29ab:00",
			zeroWant:  "0",
			richToken: "v1:c9ecf92c:1:336bd344b8ac29ab:a08d06",
			richWant:  "100000",
			draw:      func(t *homun.T) string { return fmt.Sprintf("%d", t.Draw("v", gen.Uint64())) },
		},
		{
			name:      "float_range",
			propID:    "golden:float_range",
			zeroToken: "v1:222c66e2:3:e5902472fabdeaaf:000000",
			zeroWant:  "0",
			richToken: "v1:222c66e2:3:e5902472fabdeaaf:010101",
			richWant:  "-0.1",
			draw:      func(t *homun.T) string { return fmt.Sprintf("%.6g", t.Draw("v", gen.FloatRange(-10.0, 10.0))) },
		},
		{
			name:      "string_n",
			propID:    "golden:string_n",
			zeroToken: "v1:79573afe:5:9cae1e5312bc42f2:0000000000",
			zeroWant:  `"aa"`,
			richToken: "v1:79573afe:9:1e9851696805bf1e:000000000100010000",
			richWant:  `"aaaa"`,
			draw:      func(t *homun.T) string { return fmt.Sprintf("%q", t.Draw("v", gen.StringN(2, 8))) },
		},
		{
			name:      "string_alphanum",
			propID:    "golden:string_alphanum",
			zeroToken: "v1:03aa64e8:3:59869900b2c2604e:000000",
			zeroWant:  `"a"`,
			richToken: "v1:03aa64e8:7:6242d6c60ac68762:00000100013400",
			richWant:  `"aa0"`,
			draw:      func(t *homun.T) string { return fmt.Sprintf("%q", t.Draw("v", gen.StringAlphaNum(1, 6))) },
		},
		{
			name:      "string_utf8",
			propID:    "golden:string_utf8",
			zeroToken: "v1:dc6cd6e3:1:e8b535e30bb50276:00",
			zeroWant:  `""`,
			richToken: "v1:dc6cd6e3:4:9583e9d261215317:0101a10100",
			richWant:  `"¡"`,
			draw:      func(t *homun.T) string { return fmt.Sprintf("%q", t.Draw("v", gen.StringUTF8(0, 6))) },
		},
		{
			name:      "string_regex",
			propID:    "golden:string_regex",
			zeroToken: "v1:c98d3633:8:793d52b312e42663:0000000000000000",
			zeroWant:  `"aa-0"`,
			richToken: "v1:c98d3633:14:c53fd480fdaea464:0000000001000000000100010000",
			richWant:  `"aaa-000"`,
			draw: func(t *homun.T) string {
				return fmt.Sprintf("%q", t.Draw("v", gen.StringRegex(`[a-z]{2,4}-[0-9]{1,3}`)))
			},
		},
		{
			name:      "bytes",
			propID:    "golden:bytes",
			zeroToken: "v1:4bccf2d9:3:ac39eb549a908ae0:000000",
			zeroWant:  "00",
			richToken: "v1:4bccf2d9:7:2f46d7e22121a960:00000100010100",
			richWant:  "000001",
			draw:      func(t *homun.T) string { return fmt.Sprintf("%x", t.Draw("v", gen.Bytes(1, 6))) },
		},
		{
			name:      "slice_of",
			propID:    "golden:slice_of",
			zeroToken: "v1:35052a00:1:e8b535e30bb50276:00",
			zeroWant:  "[]",
			richToken: "v1:35052a00:7:a92cdc23f4bbc70b:01000100010000",
			richWant:  "[0 0 0]",
			draw:      func(t *homun.T) string { return fmt.Sprintf("%v", t.Draw("v", gen.SliceOf(gen.IntRange(0, 10), 0, 5))) },
		},
		{
			name:      "map_of",
			propID:    "golden:map_of",
			zeroToken: "v1:c61e16e4:1:e8b535e30bb50276:00",
			zeroWant:  "map[]",
			richToken: "v1:c61e16e4:11:a0385837a91996c2:0100000000010001000000",
			richWant:  "map[a:0 b:0]",
			draw: func(t *homun.T) string {
				return fmt.Sprintf("%v", t.Draw("v", gen.MapOf(gen.StringAlphaNum(1, 3), gen.IntRange(0, 9), 0, 4)))
			},
		},
		{
			name:      "one_of",
			propID:    "golden:one_of",
			zeroToken: "v1:b188ce1a:1:5d524dbb80e3fa11:00",
			zeroWant:  "alpha",
			richToken: "v1:b188ce1a:1:5d524dbb80e3fa11:02",
			richWant:  "gamma",
			draw:      func(t *homun.T) string { return t.Draw("v", gen.OneOf("alpha", "beta", "gamma")) },
		},
		{
			name:      "one_of_gen",
			propID:    "golden:one_of_gen",
			zeroToken: "v1:7606eb5b:2:043447ee12ed4c11:0000",
			zeroWant:  "0",
			richToken: "v1:7606eb5b:2:043447ee12ed4c11:0100",
			richWant:  "100",
			draw: func(t *homun.T) string {
				return fmt.Sprintf("%d", t.Draw("v", gen.OneOfGen(gen.IntRange(0, 5), gen.IntRange(100, 105))))
			},
		},
		{
			name:      "weighted",
			propID:    "golden:weighted",
			zeroToken: "v1:d363ab13:1:5d524dbb80e3fa11:00",
			zeroWant:  "rare",
			richToken: "v1:d363ab13:1:5d524dbb80e3fa11:02",
			richWant:  "common",
			draw: func(t *homun.T) string {
				return t.Draw("v", gen.Weighted(
					gen.Weight(1, gen.Const("rare")),
					gen.Weight(3, gen.Const("mid")),
					gen.Weight(6, gen.Const("common")),
				))
			},
		},
		{
			name:      "ptr_or_nil_half",
			propID:    "golden:ptr_or_nil_half",
			zeroToken: "v1:e5eac808:1:e8b535e30bb50276:00",
			zeroWant:  "<nil>",
			richToken: "v1:e5eac808:2:3d40e325eb52010e:0101",
			richWant:  "*1",
			draw: func(t *homun.T) string {
				p := t.Draw("v", gen.PtrOrNil(0.5, gen.IntRange(0, 10)))
				if p == nil {
					return "<nil>"
				}
				return fmt.Sprintf("*%d", *p)
			},
		},
		{
			name:      "ptr_or_nil_zero_prob",
			propID:    "golden:ptr_or_nil_zero_prob",
			zeroToken: "v1:a9ee1603:1:95c0deb14286895e:00",
			zeroWant:  "*1",
			richToken: "v1:a9ee1603:1:95c0deb14286895e:04",
			richWant:  "*5",
			draw: func(t *homun.T) string {
				p := t.Draw("v", gen.PtrOrNil(0.0, gen.IntRange(1, 10)))
				if p == nil {
					return "<nil>"
				}
				return fmt.Sprintf("*%d", *p)
			},
		},
		{
			name:      "ptr_or_nil_one_prob",
			propID:    "golden:ptr_or_nil_one_prob",
			zeroToken: "v1:9700bfc7:0:e99704aa4e042e09:",
			zeroWant:  "<nil>",
			draw: func(t *homun.T) string {
				p := t.Draw("v", gen.PtrOrNil(1.0, gen.IntRange(1, 10)))
				if p == nil {
					return "<nil>"
				}
				return fmt.Sprintf("*%d", *p)
			},
		},
		{
			name:      "or_nil_half",
			propID:    "golden:or_nil_half",
			zeroToken: "v1:198d4021:1:e8b535e30bb50276:00",
			zeroWant:  "<nil>",
			richToken: "v1:198d4021:2:94e559e85073e4f5:0101",
			richWant:  "*2",
			draw: func(t *homun.T) string {
				inner := gen.IntRange(1, 10).Map(func(v int) *int { return &v })
				p := t.Draw("v", gen.OrNil(0.5, inner))
				if p == nil {
					return "<nil>"
				}
				return fmt.Sprintf("*%d", *p)
			},
		},
		{
			name:      "or_nil_zero_prob",
			propID:    "golden:or_nil_zero_prob",
			zeroToken: "v1:ea5ad35c:1:95c0deb14286895e:00",
			zeroWant:  "*1",
			richToken: "v1:ea5ad35c:1:95c0deb14286895e:04",
			richWant:  "*5",
			draw: func(t *homun.T) string {
				inner := gen.IntRange(1, 10).Map(func(v int) *int { return &v })
				p := t.Draw("v", gen.OrNil(0.0, inner))
				if p == nil {
					return "<nil>"
				}
				return fmt.Sprintf("*%d", *p)
			},
		},
		{
			name:      "or_nil_one_prob",
			propID:    "golden:or_nil_one_prob",
			zeroToken: "v1:db4ea1ca:0:e99704aa4e042e09:",
			zeroWant:  "<nil>",
			draw: func(t *homun.T) string {
				inner := gen.IntRange(1, 10).Map(func(v int) *int { return &v })
				p := t.Draw("v", gen.OrNil(1.0, inner))
				if p == nil {
					return "<nil>"
				}
				return fmt.Sprintf("*%d", *p)
			},
		},
		{
			name:      "sql_null_half",
			propID:    "golden:sql_null_half",
			zeroToken: "v1:20030266:1:e8b535e30bb50276:00",
			zeroWant:  "NULL",
			richToken: "v1:20030266:2:94e559e85073e4f5:0101",
			richWant:  "Valid(2)",
			draw: func(t *homun.T) string {
				v := t.Draw("v", gen.SQLNull(0.5, gen.IntRange(1, 10)))
				if !v.Valid {
					return "NULL"
				}
				return fmt.Sprintf("Valid(%d)", v.V)
			},
		},
		{
			name:      "sql_null_zero_prob",
			propID:    "golden:sql_null_zero_prob",
			zeroToken: "v1:c29891d5:1:95c0deb14286895e:00",
			zeroWant:  "Valid(1)",
			richToken: "v1:c29891d5:1:95c0deb14286895e:04",
			richWant:  "Valid(5)",
			draw: func(t *homun.T) string {
				v := t.Draw("v", gen.SQLNull(0.0, gen.IntRange(1, 10)))
				if !v.Valid {
					return "NULL"
				}
				return fmt.Sprintf("Valid(%d)", v.V)
			},
		},
		{
			name:      "sql_null_one_prob",
			propID:    "golden:sql_null_one_prob",
			zeroToken: "v1:b361c4f9:0:e99704aa4e042e09:",
			zeroWant:  "NULL",
			draw: func(t *homun.T) string {
				v := t.Draw("v", gen.SQLNull(1.0, gen.IntRange(1, 10)))
				if !v.Valid {
					return "NULL"
				}
				return fmt.Sprintf("Valid(%d)", v.V)
			},
		},
		{
			name:      "recursive",
			propID:    "golden:recursive",
			zeroToken: "v1:895d9a8e:2:e19991d2911ac179:0000",
			zeroWant:  "L(0)",
			richToken: "v1:895d9a8e:6:2cfe429c0e47c60b:010000000000",
			richWant:  "N(0,L(0),L(0))",
			draw: func(t *homun.T) string {
				treeGen := gen.Recursive(3,
					gen.IntRange(0, 9).Map(func(v int) *goldenTree { return &goldenTree{Val: v} }),
					func(sub homun.Gen[*goldenTree]) homun.Gen[*goldenTree] {
						return homun.Custom(func(s *homun.Source) *goldenTree {
							return &goldenTree{
								Val:   s.Draw(gen.IntRange(0, 9)),
								Left:  s.Draw(sub),
								Right: s.Draw(sub),
							}
						})
					},
				)
				return formatGoldenTree(t.Draw("v", treeGen))
			},
		},
		{
			name:      "uuid_v7",
			propID:    "golden:uuid_v7",
			zeroToken: "v1:8e7d68ad:11:94a2d5a425fa8935:0000000000000000000000",
			zeroWant:  "00000000-0000-7000-8000-000000000000",
			richToken: "v1:8e7d68ad:11:94a2d5a425fa8935:80800400000000000000000000",
			richWant:  "00000001-0000-7000-8000-000000000000",
			draw:      func(t *homun.T) string { return t.Draw("v", gen.UUIDv7()).String() },
		},
		{
			name:      "duration",
			propID:    "golden:duration",
			zeroToken: "v1:b6514866:1:c29d2c3c8c7d3d10:00",
			zeroWant:  "1s",
			richToken: "v1:b6514866:1:c29d2c3c8c7d3d10:80b4c4c321",
			richWant:  "10s",
			draw:      func(t *homun.T) string { return t.Draw("v", gen.Duration(time.Second, time.Minute)).String() },
		},
		{
			name:      "time_range",
			propID:    "golden:time_range",
			zeroToken: "v1:8ffd55f1:3:45a3cf56264c5789:000000",
			zeroWant:  "2025-01-01T00:00:00Z",
			richToken: "v1:8ffd55f1:3:45a3cf56264c5789:0080a30501",
			richWant:  "2025-01-02T00:00:00.000000001Z",
			draw:      func(t *homun.T) string { return t.Draw("v", gen.Time(t0, t1)).Format(time.RFC3339Nano) },
		},
	}
}

// TestChoiceTapeV1GoldenReplayStability locks the v1: Choice-Tape schema hashes,
// choice counts, and decoded values for core homun/gen primitives and combinators.
//
// Intentional schema changes MUST update these golden tokens and document the change
// under "### Schema Evolution Note" in CHANGELOG.md.
func TestChoiceTapeV1GoldenReplayStability(t *testing.T) {
	for _, tc := range goldenCases() {
		t.Run(tc.name, func(t *testing.T) {
			// 1. Strict replay of the zero-tape golden token must preserve schema & value.
			homun.Replay(t, tc.zeroToken, func(ht *homun.T) {
				got := tc.draw(ht)
				if got != tc.zeroWant {
					ht.Fatalf("zero replay decoded %q, want %q", got, tc.zeroWant)
				}
			}, homun.WithPropID(tc.propID))

			// 2. Fresh iteration-0 zero-tape execution must emit the exact golden zero token.
			var zeroGot string
			zRes := homun.Run(tc.propID, func(ht *homun.T) {
				zeroGot = tc.draw(ht)
				ht.Fatal("probe")
			}, homun.WithSeed(1), homun.WithChecks(1), homun.WithNoCache())
			if zRes.Replay != tc.zeroToken {
				t.Fatalf("zero-tape token drifted:\n got: %s\nwant: %s\n(if intentional, update golden_replay_test.go and add a Schema Evolution Note in CHANGELOG.md)",
					zRes.Replay, tc.zeroToken)
			}
			if zeroGot != tc.zeroWant {
				t.Fatalf("zero-tape value drifted: got %q, want %q", zeroGot, tc.zeroWant)
			}

			// 3. Strict replay of the non-trivial rich token must preserve schema & value.
			if tc.richToken != "" {
				homun.Replay(t, tc.richToken, func(ht *homun.T) {
					got := tc.draw(ht)
					if got != tc.richWant {
						ht.Fatalf("rich replay decoded %q, want %q", got, tc.richWant)
					}
				}, homun.WithPropID(tc.propID))
			}
		})
	}
}
