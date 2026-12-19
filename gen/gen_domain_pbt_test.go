package gen_test

import (
	"encoding/json"
	"io/fs"
	"math/big"
	"net/url"
	"strings"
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
}

func TestGen_PBT_DomainGeneratorsValidAndInBounds(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		rLo := ht.Draw("rLo", gen.FloatRange[float64](-100, 100))
		rHi := ht.Draw("rHi", gen.FloatRange[float64](rLo, 100))
		iLo := ht.Draw("iLo", gen.FloatRange[float64](-100, 100))
		iHi := ht.Draw("iHi", gen.FloatRange[float64](iLo, 100))
		c := ht.Draw("c", gen.ComplexRange[complex128](rLo, rHi, iLo, iHi))
		ht.Always("complex_real_in_bounds", real(c) >= rLo && real(c) <= rHi)
		ht.Always("complex_imag_in_bounds", imag(c) >= iLo && imag(c) <= iHi)

		lo := big.NewInt(ht.Draw("bigLo", gen.IntRange[int64](-1000, 1000)))
		hi := big.NewInt(ht.Draw("bigHi", gen.IntRange[int64](lo.Int64(), 2000)))
		bi := ht.Draw("bi", gen.BigIntRange(lo, hi))
		ht.Always("bigint_in_bounds", bi != nil && bi.Cmp(lo) >= 0 && bi.Cmp(hi) <= 0)

		br := ht.Draw("br", gen.BigRat(32))
		ht.Always("bigrat_valid_denom", br != nil && br.Denom().Sign() > 0)

		p := ht.Draw("fsPath", gen.FSPath(4))
		ht.Always("fspath_valid", fs.ValidPath(p))

		rawJSON := ht.Draw("rawJSON", gen.JSONRawMessage(3))
		ht.Always("json_raw_valid", json.Valid(rawJSON))

		txtJSON := ht.Draw("txtJSON", gen.JSONTextValue(3))
		ht.Always("json_text_valid", json.Valid(txtJSON))

		u := ht.Draw("url", gen.ParsedURL())
		parsed, err := url.Parse(u.String())
		ht.Always("url_roundtrip", err == nil && parsed != nil && parsed.Scheme == u.Scheme)

		email := ht.Draw("email", gen.Email())
		ht.Always("email_has_at", strings.Count(email, "@") == 1)

		ip := ht.Draw("ip", gen.NetIP())
		ht.Always("ip_v4_or_v6_len", len(ip) == 4 || len(ip) == 16)

		ipnet := ht.Draw("ipnet", gen.NetIPNet())
		ht.Always("ipnet_valid", ipnet != nil && len(ipnet.IP) > 0 && len(ipnet.Mask) > 0)

		mac := ht.Draw("mac", gen.MACAddr())
		ht.Always("mac_eui48_or_eui64", len(mac) == 6 || len(mac) == 8)

		nullInt := ht.Draw("nullInt", gen.SQLNull(0.3, gen.IntRange(10, 20)))
		if nullInt.Valid {
			ht.Always("sqlnull_in_range", nullInt.V >= 10 && nullInt.V <= 20)
		}
		ht.Sometimes("sqlnull_valid", nullInt.Valid)
		ht.Sometimes("sqlnull_null", !nullInt.Valid)
	}, homun.WithChecks(80), homun.WithWorkers(4), homun.WithExpectReached("sqlnull_valid", "sqlnull_null"))
}
