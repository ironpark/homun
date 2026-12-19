package gen_test

import (
	"encoding/json"
	"io/fs"
	"math/big"
	"net"
	"net/mail"
	"net/url"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestGen_PBT_OrNilProbabilitiesAndShrinking(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		neverNil := ht.Draw("neverNil", gen.OrNil(0, gen.IntRange(1, 100).Map(func(v int) *int { return &v })))
		alwaysNil := ht.Draw("alwaysNil", gen.OrNil(1, gen.IntRange(1, 100).Map(func(v int) *int { return &v })))
		maybe := ht.Draw("maybe", gen.OrNil(0.5, gen.IntRange(1, 100).Map(func(v int) *int { return &v })))

		ht.Always("prob0_never_nil", neverNil != nil && *neverNil >= 1 && *neverNil <= 100)
		ht.Always("prob1_always_nil", alwaysNil == nil)
		ht.Sometimes("maybe_nil", maybe == nil)
		ht.Sometimes("maybe_non_nil", maybe != nil)
	}, homun.WithChecks(80), homun.WithWorkers(4), homun.WithExpectReached("maybe_nil", "maybe_non_nil"))

	t.Run("shrinks_non_nil_to_nil_on_unconditional_fail", func(t *testing.T) {
		var shrunk *int
		res := homun.Run("ornil_shrink_to_nil", func(ht *homun.T) {
			p := ht.Draw("p", gen.OrNil(0.05, gen.IntRange(10, 100).Map(func(v int) *int { return &v })))
			shrunk = p
			ht.Fatal("always fail")
		}, homun.WithChecks(20), homun.WithSeed(7), homun.WithNoCache())
		if res.Passed {
			t.Fatal("expected failure")
		}
		if shrunk != nil {
			t.Fatalf("expected OrNil to shrink to nil on unconditional fail, got %d", *shrunk)
		}
	})

	t.Run("shrinks_inner_value_on_non_nil_only_fail", func(t *testing.T) {
		var shrunk *int
		res := homun.Run("ornil_shrink_inner", func(ht *homun.T) {
			p := ht.Draw("p", gen.OrNil(0.5, gen.IntRange(1, 100).Map(func(v int) *int { return &v })))
			if p != nil && *p >= 25 {
				shrunk = p
				ht.Fatalf("non-nil value %d >= 25", *p)
			}
		}, homun.WithChecks(200), homun.WithSeed(13), homun.WithNoCache())
		if res.Passed {
			t.Fatal("expected failure")
		}
		if shrunk == nil || *shrunk != 25 {
			t.Fatalf("expected OrNil inner value to shrink to 25, got %v", shrunk)
		}
	})
}

func TestGen_PBT_DomainGeneratorsValidAndInBounds(t *testing.T) {
	maxRatDenom := new(big.Int).Lsh(big.NewInt(1), 32)
	bigOne := big.NewInt(1)

	homun.Check(t, func(ht *homun.T) {
		rLo := ht.Draw("rLo", gen.FloatRange[float64](-100, 100))
		rHi := ht.Draw("rHi", gen.FloatRange[float64](rLo, 100))
		iLo := ht.Draw("iLo", gen.FloatRange[float64](-100, 100))
		iHi := ht.Draw("iHi", gen.FloatRange[float64](iLo, 100))
		c := ht.Draw("c", gen.ComplexRange[complex128](rLo, rHi, iLo, iHi))
		ht.Always("complex128_real_in_bounds", real(c) >= rLo && real(c) <= rHi)
		ht.Always("complex128_imag_in_bounds", imag(c) >= iLo && imag(c) <= iHi)

		rLo32 := ht.Draw("rLo32", gen.FloatRange[float32](-100, 100))
		rHi32 := ht.Draw("rHi32", gen.FloatRange[float32](rLo32, 100))
		iLo32 := ht.Draw("iLo32", gen.FloatRange[float32](-100, 100))
		iHi32 := ht.Draw("iHi32", gen.FloatRange[float32](iLo32, 100))
		c64 := ht.Draw("c64", gen.ComplexRange[complex64](float64(rLo32), float64(rHi32), float64(iLo32), float64(iHi32)))
		ht.Always("complex64_real_in_bounds", real(c64) >= rLo32 && real(c64) <= rHi32)
		ht.Always("complex64_imag_in_bounds", imag(c64) >= iLo32 && imag(c64) <= iHi32)

		lo := big.NewInt(ht.Draw("bigLo", gen.IntRange[int64](-1000, 1000)))
		hi := big.NewInt(ht.Draw("bigHi", gen.IntRange[int64](lo.Int64(), 2000)))
		bi := ht.Draw("bi", gen.BigIntRange(lo, hi))
		ht.Always("bigint_in_bounds", bi != nil && bi.Cmp(lo) >= 0 && bi.Cmp(hi) <= 0)

		// Multi-limb (>64-bit) BigIntRange and lo == hi degenerate range.
		wideA := ht.Draw("wideA", gen.BigInt(128))
		wideB := ht.Draw("wideB", gen.BigInt(128))
		wideLo, wideHi := wideA, wideB
		if wideLo.Cmp(wideHi) > 0 {
			wideLo, wideHi = wideHi, wideLo
		}
		wideVal := ht.Draw("wideVal", gen.BigIntRange(wideLo, wideHi))
		ht.Always("bigint_wide_in_bounds", wideVal != nil && wideVal.Cmp(wideLo) >= 0 && wideVal.Cmp(wideHi) <= 0)
		ht.Sometimes("bigint_wide_gt_64bit", wideVal.BitLen() > 64)

		eqVal := ht.Draw("eqVal", gen.BigIntRange(wideLo, wideLo))
		ht.Always("bigint_eq_bounds", eqVal != nil && eqVal.Cmp(wideLo) == 0 && eqVal != wideLo)

		br := ht.Draw("br", gen.BigRat(32))
		gcd := new(big.Int).GCD(nil, nil, new(big.Int).Abs(br.Num()), br.Denom())
		ht.Always("bigrat_valid_denom", br != nil && br.Denom().Sign() > 0)
		ht.Always("bigrat_bitlen_bounds", br.Num().BitLen() <= 32 && br.Denom().Cmp(maxRatDenom) <= 0)
		ht.Always("bigrat_reduced", gcd.Cmp(bigOne) == 0)

		p := ht.Draw("fsPath", gen.FSPath(4))
		ht.Always("fspath_valid", fs.ValidPath(p))

		rawJSON := ht.Draw("rawJSON", gen.JSONRawMessage(3))
		ht.Always("json_raw_valid", json.Valid(rawJSON))

		txtJSON := ht.Draw("txtJSON", gen.JSONTextValue(3))
		ht.Always("json_text_valid", json.Valid(txtJSON))

		u := ht.Draw("url", gen.ParsedURL())
		parsed, err := url.Parse(u.String())
		ht.Always("url_roundtrip", err == nil && parsed != nil && parsed.String() == u.String())

		email := ht.Draw("email", gen.Email())
		addr, mailErr := mail.ParseAddress(email)
		ht.Always("email_rfc5322_valid", mailErr == nil && addr != nil && addr.Address == email)

		ip := ht.Draw("ip", gen.NetIP())
		ht.Always("ip_v4_or_v6_len", len(ip) == 4 || len(ip) == 16)

		ipnet := ht.Draw("ipnet", gen.NetIPNet())
		cidrIP, cidrNet, cidrErr := net.ParseCIDR(ipnet.String())
		ht.Always("ipnet_valid", ipnet != nil && len(ipnet.IP) > 0 && len(ipnet.Mask) > 0 && ipnet.Contains(ipnet.IP))
		ht.Always("ipnet_cidr_roundtrip", cidrErr == nil && cidrNet != nil && cidrNet.String() == ipnet.String() && cidrIP.Equal(ipnet.IP))

		mac := ht.Draw("mac", gen.MACAddr())
		ht.Always("mac_eui48_or_eui64", len(mac) == 6 || len(mac) == 8)

		nullInt := ht.Draw("nullInt", gen.SQLNull(0.3, gen.IntRange(10, 20)))
		if nullInt.Valid {
			ht.Always("sqlnull_in_range", nullInt.V >= 10 && nullInt.V <= 20)
		}
		ht.Sometimes("sqlnull_valid", nullInt.Valid)
		ht.Sometimes("sqlnull_null", !nullInt.Valid)
	}, homun.WithChecks(80), homun.WithWorkers(4), homun.WithExpectReached("sqlnull_valid", "sqlnull_null", "bigint_wide_gt_64bit"))
}
