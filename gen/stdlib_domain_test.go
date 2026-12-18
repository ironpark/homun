package gen_test

import (
	"database/sql"
	"encoding/json/v2"
	"io/fs"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestComplexGenerators(t *testing.T) {
	type myComplex complex128

	homun.Check(t, func(ht *homun.T) {
		c128 := ht.Draw("c128", gen.Complex128())
		if math.IsNaN(real(c128)) || math.IsInf(real(c128), 0) || math.IsNaN(imag(c128)) || math.IsInf(imag(c128), 0) {
			ht.Fatalf("expected finite complex128, got %v", c128)
		}
		c64 := ht.Draw("c64", gen.Complex64())
		if math.IsNaN(float64(real(c64))) || math.IsInf(float64(real(c64)), 0) ||
			math.IsNaN(float64(imag(c64))) || math.IsInf(float64(imag(c64)), 0) {
			ht.Fatalf("expected finite complex64, got %v", c64)
		}
		cr := ht.Draw("cr", gen.ComplexRange[myComplex](-5, 5, -2, 2))
		if real(cr) < -5 || real(cr) > 5 || imag(cr) < -2 || imag(cr) > 2 {
			ht.Fatalf("ComplexRange out of bounds: %v", cr)
		}
		cr64 := ht.Draw("cr64", gen.ComplexRange[complex64](-10, 10, 1, 4))
		if real(cr64) < -10 || real(cr64) > 10 || imag(cr64) < 1 || imag(cr64) > 4 {
			ht.Fatalf("ComplexRange[complex64] out of bounds: %v", cr64)
		}
	}, homun.WithChecks(64), homun.WithSeed(1), homun.WithNoCache())

	// WithSpecialFloats produces non-finite values eventually.
	sawSpecial := false
	homun.Run("complex_special", func(ht *homun.T) {
		c := ht.Draw("c", gen.Complex128(gen.WithSpecialFloats()))
		if math.IsNaN(real(c)) || math.IsInf(real(c), 0) || math.IsNaN(imag(c)) || math.IsInf(imag(c), 0) {
			sawSpecial = true
		}
	}, homun.WithChecks(128), homun.WithSeed(7), homun.WithNoCache())
	if !sawSpecial {
		t.Fatalf("expected Complex128(WithSpecialFloats) to generate at least one special value")
	}

	// Shrinking prefers 0+0i.
	res := homun.Run("complex_shrink", func(ht *homun.T) {
		_ = ht.Draw("c", gen.Complex128())
		ht.Fatalf("always fail")
	}, homun.WithChecks(32), homun.WithSeed(3), homun.WithNoCache())
	if res.Passed || !strings.Contains(res.FailureReport, "(0+0i)") {
		t.Fatalf("expected Complex128 to shrink to (0+0i), got:\n%s", res.FailureReport)
	}
}

func TestSQLNullGenerator(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		ns := ht.Draw("ns", gen.SQLNull(0.3, gen.StringAlphaNum(1, 8)))
		if !ns.Valid && ns.V != "" {
			ht.Fatalf("null sql.Null must have zero V, got %+v", ns)
		}
		if ns.Valid && len(ns.V) == 0 {
			ht.Fatalf("valid sql.Null expected non-empty string, got %+v", ns)
		}
		ht.Cover("null", 10, !ns.Valid)
		ht.Cover("valid", 30, ns.Valid)

		alwaysValid := ht.Draw("av", gen.SQLNull(0, gen.IntRange(1, 5)))
		if !alwaysValid.Valid || alwaysValid.V < 1 || alwaysValid.V > 5 {
			ht.Fatalf("nullProb=0 produced %+v", alwaysValid)
		}
		alwaysNull := ht.Draw("an", gen.SQLNull(1, gen.IntRange(1, 5)))
		if alwaysNull.Valid {
			ht.Fatalf("nullProb=1 produced %+v", alwaysNull)
		}
	}, homun.WithChecks(128), homun.WithSeed(11), homun.WithNoCache())

	// Shrinking prefers {Valid: false}.
	var shrunk sql.Null[int]
	res := homun.Run("sql_null_shrink", func(ht *homun.T) {
		v := ht.Draw("n", gen.SQLNull(0.3, gen.IntRange(1, 100)))
		shrunk = v
		ht.Fatalf("fail")
	}, homun.WithChecks(32), homun.WithSeed(5), homun.WithNoCache())
	if res.Passed {
		t.Fatalf("expected failure")
	}
	if shrunk.Valid {
		t.Fatalf("expected SQLNull to shrink to Valid=false, got %+v", shrunk)
	}
}

func TestBigIntAndBigRatGenerators(t *testing.T) {
	limit128 := new(big.Int).Lsh(big.NewInt(1), 128) // 2^128
	negLimit128 := new(big.Int).Neg(limit128)

	lo := new(big.Int).Neg(new(big.Int).Lsh(big.NewInt(1), 80))
	hi := new(big.Int).Lsh(big.NewInt(1), 100)
	loOrig := new(big.Int).Set(lo)
	hiOrig := new(big.Int).Set(hi)
	rangeGen := gen.BigIntRange(lo, hi)
	// Mutate caller bounds after construction to verify defensive cloning.
	lo.SetInt64(999)
	hi.SetInt64(-999)

	posLo := new(big.Int).Lsh(big.NewInt(1), 70)
	posHi := new(big.Int).Lsh(big.NewInt(1), 75)
	negLo := new(big.Int).Neg(posHi)
	negHi := new(big.Int).Neg(posLo)

	homun.Check(t, func(ht *homun.T) {
		v := ht.Draw("b128", gen.BigInt(128))
		if v == nil || v.Cmp(negLimit128) <= 0 || v.Cmp(limit128) >= 0 {
			ht.Fatalf("BigInt(128) out of range: %v", v)
		}
		ht.Cover("gt_max_int64", 10, v.BitLen() > 64)

		r := ht.Draw("brange", rangeGen)
		if r.Cmp(loOrig) < 0 || r.Cmp(hiOrig) > 0 {
			ht.Fatalf("BigIntRange out of [%s, %s]: %s", loOrig, hiOrig, r)
		}
		rp := ht.Draw("bpos", gen.BigIntRange(posLo, posHi))
		if rp.Cmp(posLo) < 0 || rp.Cmp(posHi) > 0 {
			ht.Fatalf("positive BigIntRange out of bounds: %s", rp)
		}
		rn := ht.Draw("bneg", gen.BigIntRange(negLo, negHi))
		if rn.Cmp(negLo) < 0 || rn.Cmp(negHi) > 0 {
			ht.Fatalf("negative BigIntRange out of bounds: %s", rn)
		}

		rat := ht.Draw("rat", gen.BigRat(96))
		if rat == nil || rat.Denom().Sign() <= 0 {
			ht.Fatalf("invalid BigRat: %v", rat)
		}
	}, homun.WithChecks(128), homun.WithSeed(19), homun.WithNoCache())

	// Shrinking BigInt toward 0 and BigRat toward 0/1.
	var shrunkBI *big.Int
	var shrunkRat *big.Rat
	res := homun.Run("big_shrink", func(ht *homun.T) {
		shrunkBI = ht.Draw("bi", gen.BigInt(128))
		shrunkRat = ht.Draw("rat", gen.BigRat(64))
		ht.Fatalf("fail")
	}, homun.WithChecks(32), homun.WithSeed(2), homun.WithNoCache())
	if res.Passed {
		t.Fatalf("expected failure")
	}
	if shrunkBI.Sign() != 0 {
		t.Fatalf("expected BigInt to shrink to 0, got %s", shrunkBI)
	}
	if shrunkRat.Sign() != 0 || shrunkRat.Denom().Cmp(big.NewInt(1)) != 0 {
		t.Fatalf("expected BigRat to shrink to 0/1, got %s", shrunkRat)
	}
}

func TestNetworkURLJSONFSHTTPMailAndTimeZoneGenerators(t *testing.T) {
	loTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	hiTime := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)

	homun.Check(t, func(ht *homun.T) {
		u := ht.Draw("url", gen.ParsedURL())
		if u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			ht.Fatalf("invalid ParsedURL: %+v", u)
		}
		reparsed, err := url.Parse(u.String())
		if err != nil || reparsed.String() != u.String() {
			ht.Fatalf("ParsedURL round-trip failed for %q: %v", u.String(), err)
		}

		uv := ht.Draw("uv", gen.URLValues())
		if uv == nil {
			ht.Fatalf("URLValues returned nil map")
		}
		if _, err := url.ParseQuery(uv.Encode()); err != nil {
			ht.Fatalf("URLValues.Encode invalid: %v", err)
		}

		rawMsg := ht.Draw("raw", gen.JSONRawMessage(3))
		var parsed any
		if err := json.Unmarshal(rawMsg, &parsed); err != nil {
			ht.Fatalf("JSONRawMessage invalid JSON %q: %v", string(rawMsg), err)
		}
		jsVal := ht.Draw("jsv", gen.JSONTextValue(3))
		if !jsVal.IsValid() {
			ht.Fatalf("JSONTextValue not valid: %q", string(jsVal))
		}

		ip := ht.Draw("ip", gen.NetIP())
		if len(ip) != net.IPv4len && len(ip) != net.IPv6len {
			ht.Fatalf("NetIP invalid length %d: %v", len(ip), ip)
		}
		ipNet := ht.Draw("ipnet", gen.NetIPNet())
		if ipNet == nil || !ipNet.Contains(ipNet.IP) {
			ht.Fatalf("NetIPNet invalid or unmasked: %v", ipNet)
		}
		if _, _, err := net.ParseCIDR(ipNet.String()); err != nil {
			ht.Fatalf("NetIPNet.String() %q failed ParseCIDR: %v", ipNet.String(), err)
		}

		mac := ht.Draw("mac", gen.MACAddr())
		if len(mac) != 6 && len(mac) != 8 {
			ht.Fatalf("MACAddr invalid length %d", len(mac))
		}
		if _, err := net.ParseMAC(mac.String()); err != nil {
			ht.Fatalf("MACAddr.String() %q failed ParseMAC: %v", mac.String(), err)
		}

		p := ht.Draw("fspath", gen.FSPath(4))
		if !fs.ValidPath(p) {
			ht.Fatalf("FSPath(%q) failed fs.ValidPath", p)
		}
		mode := ht.Draw("mode", gen.FileMode())
		if mode > 0o777 {
			ht.Fatalf("FileMode out of permission range: %#o", mode)
		}

		method := ht.Draw("method", gen.HTTPMethod())
		if method == "" {
			ht.Fatalf("empty HTTPMethod")
		}
		hdr := ht.Draw("hdr", gen.HTTPHeader())
		for k, vs := range hdr {
			if http.CanonicalHeaderKey(k) != k {
				ht.Fatalf("HTTPHeader non-canonical key %q", k)
			}
			for _, v := range vs {
				if strings.ContainsAny(v, "\r\n") {
					ht.Fatalf("HTTPHeader value contains CR/LF: %q", v)
				}
			}
		}
		ck := ht.Draw("cookie", gen.HTTPCookie())
		if ck == nil || ck.Name == "" {
			ht.Fatalf("invalid HTTPCookie: %+v", ck)
		}
		if err := ck.Valid(); err != nil {
			ht.Fatalf("HTTPCookie.Valid() failed for %+v: %v", ck, err)
		}

		email := ht.Draw("email", gen.Email())
		if _, err := mail.ParseAddress(email); err != nil {
			ht.Fatalf("Email %q failed mail.ParseAddress: %v", email, err)
		}
		ma := ht.Draw("mailaddr", gen.MailAddress())
		if ma == nil {
			ht.Fatalf("nil MailAddress")
		}
		parsedMA, err := mail.ParseAddress(ma.String())
		if err != nil || parsedMA.Address != ma.Address {
			ht.Fatalf("MailAddress round-trip failed for %q: err=%v parsed=%+v", ma.String(), err, parsedMA)
		}

		loc := ht.Draw("tz", gen.TimeZone())
		if loc == nil {
			ht.Fatalf("nil TimeZone")
		}
		twz := ht.Draw("twz", gen.TimeWithZone(loTime, hiTime))
		if twz.Before(loTime) || twz.After(hiTime) {
			ht.Fatalf("TimeWithZone %s outside [%s, %s]", twz, loTime, hiTime)
		}
		_, off := twz.Zone()
		if off < -12*3600 || off > 14*3600 || off%900 != 0 {
			ht.Fatalf("TimeWithZone unexpected offset %d", off)
		}
		ht.Cover("non_utc_tz", 15, off != 0)
	}, homun.WithChecks(128), homun.WithSeed(42), homun.WithNoCache())

	// Verify shrinking to minimal zero-tape values across Tier 1-2 domain generators.
	var (
		sURL    *url.URL
		sPath   string
		sEmail  string
		sCookie *http.Cookie
		sMethod string
		sLoc    *time.Location
		sMode   fs.FileMode
	)
	res := homun.Run("domain_minimal_shrink", func(ht *homun.T) {
		sURL = ht.Draw("u", gen.ParsedURL())
		sPath = ht.Draw("p", gen.FSPath(4))
		sEmail = ht.Draw("e", gen.Email())
		sCookie = ht.Draw("c", gen.HTTPCookie())
		sMethod = ht.Draw("m", gen.HTTPMethod())
		sLoc = ht.Draw("tz", gen.TimeZone())
		sMode = ht.Draw("fm", gen.FileMode())
		ht.Fatalf("shrink all")
	}, homun.WithChecks(32), homun.WithSeed(9), homun.WithNoCache())
	if res.Passed {
		t.Fatalf("expected failure")
	}
	if sURL.String() != "http://a.com" {
		t.Fatalf("ParsedURL shrunk to %q, want http://a.com", sURL.String())
	}
	if sPath != "." {
		t.Fatalf("FSPath shrunk to %q, want .", sPath)
	}
	if sEmail != "a@a.com" {
		t.Fatalf("Email shrunk to %q, want a@a.com", sEmail)
	}
	if sCookie.Name != "a" || sCookie.Value != "" {
		t.Fatalf("HTTPCookie shrunk to %+v, want Name=a Value=''", sCookie)
	}
	if sMethod != http.MethodGet {
		t.Fatalf("HTTPMethod shrunk to %q, want GET", sMethod)
	}
	if sLoc != time.UTC {
		t.Fatalf("TimeZone shrunk to %v, want UTC", sLoc)
	}
	if sMode != 0 {
		t.Fatalf("FileMode shrunk to %#o, want 0", sMode)
	}
}

func TestStdlibDomainInvalidArgPanics(t *testing.T) {
	mustPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s: expected panic, did not panic", name)
			}
		}()
		fn()
	}
	mustPanic("SQLNull_neg", func() { gen.SQLNull(-0.1, gen.Int()) })
	mustPanic("SQLNull_gt1", func() { gen.SQLNull(1.1, gen.Int()) })
	mustPanic("BigInt_neg", func() { gen.BigInt(-1) })
	mustPanic("BigInt_huge", func() { gen.BigInt(5000) })
	mustPanic("BigIntRange_nil", func() { gen.BigIntRange(nil, big.NewInt(1)) })
	mustPanic("BigIntRange_inverted", func() { gen.BigIntRange(big.NewInt(5), big.NewInt(1)) })
	mustPanic("BigRat_zero", func() { gen.BigRat(0) })
	mustPanic("FSPath_zero", func() { gen.FSPath(0) })
	mustPanic("FSPath_huge", func() { gen.FSPath(64) })
	mustPanic("ComplexRange_c64_overflow", func() { gen.ComplexRange[complex64](-1e300, 1e300, 0, 1) })
}
