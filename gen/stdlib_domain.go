package gen

import (
	"database/sql"
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io/fs"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/homun"
)

// SQLNull generates database/sql.Null[T] values, returning a null ({Valid: false}) with
// probability nullProb and a valid value drawn from elem otherwise.
// Choice 0 is always {Valid: false} when nullProb > 0 so an all-zero tape produces a null
// value and shrinking prefers null before shrinking the inner value.
func SQLNull[T any](nullProb float64, elem homun.Gen[T]) homun.Gen[sql.Null[T]] {
	requireNonZeroGen("gen.SQLNull", elem)
	if math.IsNaN(nullProb) || nullProb < 0 || nullProb > 1 {
		panic(fmt.Sprintf("gen.SQLNull: nullProb (%v) must be in [0, 1]", nullProb))
	}
	if nullProb == 0 {
		return homun.Custom(func(s *homun.Source) sql.Null[T] {
			return sql.Null[T]{V: s.Draw(elem), Valid: true}
		})
	}
	if nullProb == 1 {
		return homun.Custom(func(_ *homun.Source) sql.Null[T] {
			return sql.Null[T]{}
		})
	}
	nonNullProb := 1.0 - nullProb
	return homun.Custom(func(s *homun.Source) sql.Null[T] {
		if !s.DrawBool(nonNullProb) {
			return sql.Null[T]{}
		}
		return sql.Null[T]{V: s.Draw(elem), Valid: true}
	})
}

const maxBigIntBits = 4096

var bigOne = big.NewInt(1)

func bigIntBitEdges(maxBits int) []uint64 {
	raw := []int{0, 1, 8, 16, 32, 63, 64, 127, 128, 255, 256, 512, 1024, maxBits}
	edges := make([]uint64, 0, len(raw))
	for _, b := range raw {
		if b <= maxBits && (len(edges) == 0 || uint64(b) != edges[len(edges)-1]) {
			edges = append(edges, uint64(b))
		}
	}
	return edges
}

func drawBigUintMaxBits(s *homun.Source, maxBits int, bitEdges []uint64) *big.Int {
	if maxBits == 0 {
		return big.NewInt(0)
	}
	bitLen := int(s.DrawBiasedEdges(uint64(maxBits), 0.20, bitEdges))
	if bitLen == 0 {
		return big.NewInt(0)
	}
	// Edge-bias toward power-of-2 boundaries (2^(bitLen-1) and 2^bitLen - 1).
	if s.DrawBool(0.15) {
		if s.DrawBool(0.5) {
			v := new(big.Int).Lsh(bigOne, uint(bitLen))
			return v.Sub(v, bigOne)
		}
		return new(big.Int).Lsh(bigOne, uint(bitLen-1))
	}
	nBytes := (bitLen + 7) / 8
	topBits := bitLen % 8
	if topBits == 0 {
		topBits = 8
	}
	topMask := uint64((1 << topBits) - 1)
	buf := make([]byte, nBytes)
	buf[0] = byte(s.DrawUint64(topMask))
	for i := 1; i < nBytes; i++ {
		buf[i] = byte(s.DrawUint64(255))
	}
	return new(big.Int).SetBytes(buf)
}

func drawBigUintBounded(s *homun.Source, maxVal *big.Int) *big.Int {
	if maxVal.Sign() <= 0 {
		return big.NewInt(0)
	}
	if maxVal.IsUint64() {
		return new(big.Int).SetUint64(s.DrawBiasedUint64(maxVal.Uint64(), 0.15))
	}
	// Optional boundary pick: choice 0 = 0, choice 1 = maxVal.
	if s.DrawBool(0.10) {
		if s.DrawBool(0.5) {
			return new(big.Int).Set(maxVal)
		}
		return big.NewInt(0)
	}
	maxBytes := maxVal.Bytes()
	L := len(maxBytes)
	byteLen := int(s.DrawBiasedUint64(uint64(L), 0.15))
	if byteLen == 0 {
		return big.NewInt(0)
	}
	buf := make([]byte, byteLen)
	if byteLen < L {
		for i := range buf {
			buf[i] = byte(s.DrawUint64(255))
		}
		return new(big.Int).SetBytes(buf)
	}
	tight := true
	for i := range L {
		if tight {
			b := byte(s.DrawUint64(uint64(maxBytes[i])))
			buf[i] = b
			if b < maxBytes[i] {
				tight = false
			}
		} else {
			buf[i] = byte(s.DrawUint64(255))
		}
	}
	return new(big.Int).SetBytes(buf)
}

// BigInt generates arbitrary-precision signed *big.Int values with magnitude up to maxBits bits
// (i.e. strictly within [-(2^maxBits - 1), 2^maxBits - 1]), edge-biasing toward 0 and power-of-2
// boundaries (2^63, 2^64-1, 2^128-1, ...).
// maxBits must be in [0, 4096]. An all-zero tape produces 0; each draw returns a fresh *big.Int.
func BigInt(maxBits int) homun.Gen[*big.Int] {
	if maxBits < 0 || maxBits > maxBigIntBits {
		panic(fmt.Sprintf("gen.BigInt: maxBits (%d) must be in [0, %d]", maxBits, maxBigIntBits))
	}
	if maxBits == 0 {
		return homun.Custom(func(_ *homun.Source) *big.Int {
			return big.NewInt(0)
		})
	}
	edges := bigIntBitEdges(maxBits)
	return homun.Custom(func(s *homun.Source) *big.Int {
		v := drawBigUintMaxBits(s, maxBits, edges)
		if v.Sign() == 0 {
			return v
		}
		if s.DrawBool(0.5) {
			v.Neg(v)
		}
		return v
	})
}

// BigIntRange generates *big.Int values strictly within the closed interval [minVal, maxVal],
// shrinking toward 0 when 0 is within the interval (or toward the endpoint closest to 0).
// Both bounds are cloned at construction time so later mutations by the caller do not affect draws.
func BigIntRange(minVal, maxVal *big.Int) homun.Gen[*big.Int] {
	if minVal == nil || maxVal == nil {
		panic("gen.BigIntRange: minVal and maxVal must not be nil")
	}
	if minVal.Cmp(maxVal) > 0 {
		panic(fmt.Sprintf("gen.BigIntRange: min (%s) > max (%s)", minVal.String(), maxVal.String()))
	}
	lo := new(big.Int).Set(minVal)
	hi := new(big.Int).Set(maxVal)
	if lo.Cmp(hi) == 0 {
		return homun.Custom(func(_ *homun.Source) *big.Int {
			return new(big.Int).Set(lo)
		})
	}
	if lo.Sign() <= 0 && hi.Sign() >= 0 {
		negMax := new(big.Int).Neg(lo) // >= 0
		if hi.Sign() == 0 {
			// Interval [lo, 0]: 0 is at choice 0, shrinks toward 0.
			return homun.Custom(func(s *homun.Source) *big.Int {
				d := drawBigUintBounded(s, negMax)
				if d.Sign() != 0 {
					d.Neg(d)
				}
				return d
			})
		}
		if lo.Sign() == 0 {
			// Interval [0, hi]: 0 is at choice 0, shrinks toward 0.
			return homun.Custom(func(s *homun.Source) *big.Int {
				return drawBigUintBounded(s, hi)
			})
		}
		negSpanMinus1 := new(big.Int).Sub(negMax, bigOne)
		return homun.Custom(func(s *homun.Source) *big.Int {
			if s.DrawBool(0.5) {
				d := drawBigUintBounded(s, negSpanMinus1)
				d.Add(d, bigOne)
				return d.Neg(d)
			}
			return drawBigUintBounded(s, hi)
		})
	}
	span := new(big.Int).Sub(hi, lo)
	if lo.Sign() > 0 {
		return homun.Custom(func(s *homun.Source) *big.Int {
			d := drawBigUintBounded(s, span)
			return d.Add(d, lo)
		})
	}
	// Both negative: hi is closest to 0, so choice 0 yields hi and shrinks toward hi.
	return homun.Custom(func(s *homun.Source) *big.Int {
		d := drawBigUintBounded(s, span)
		return d.Sub(hi, d)
	})
}

// BigRat generates arbitrary-precision rational *big.Rat values with numerator and positive
// denominator up to maxBits bits (denominator is always >= 1, never zero).
// maxBits must be in [1, 4096]. An all-zero tape produces 0/1; each draw returns a fresh *big.Rat.
func BigRat(maxBits int) homun.Gen[*big.Rat] {
	if maxBits < 1 || maxBits > maxBigIntBits {
		panic(fmt.Sprintf("gen.BigRat: maxBits (%d) must be in [1, %d]", maxBits, maxBigIntBits))
	}
	numGen := BigInt(maxBits)
	edges := bigIntBitEdges(maxBits)
	return homun.Custom(func(s *homun.Source) *big.Rat {
		num := s.Draw(numGen)
		denom := drawBigUintMaxBits(s, maxBits, edges)
		denom.Add(denom, bigOne) // always >= 1
		return new(big.Rat).SetFrac(num, denom)
	})
}

// ParsedURL generates valid *net/url.URL values (http/https scheme, lowercase DNS host,
// optional port, path segments, query parameters, and optional fragment) guaranteed to
// round-trip cleanly through url.Parse(u.String()).
// An all-zero tape produces http://a.com; each draw returns a fresh *url.URL.
func ParsedURL() homun.Gen[*url.URL] {
	baseGen := URL()
	return homun.Custom(func(s *homun.Source) *url.URL {
		raw := s.Draw(baseGen)
		if s.DrawBool(0.20) {
			var sb strings.Builder
			sb.Grow(len(raw) + 8)
			sb.WriteString(raw)
			sb.WriteByte('#')
			writeLowerAlphaNum(&sb, s, 1, 8)
			raw = sb.String()
		}
		u, err := url.Parse(raw)
		if err != nil {
			panic(fmt.Sprintf("gen.ParsedURL: unexpected url.Parse(%q) error: %v", raw, err))
		}
		return u
	})
}

// URLValues generates valid net/url.Values maps with 0..4 keys and 1..3 values per key.
// An all-zero tape produces an empty non-nil url.Values{}.
func URLValues() homun.Gen[url.Values] {
	valGen := StringAlphaNum(0, 12)
	return homun.Custom(func(s *homun.Source) url.Values {
		out := make(url.Values)
		s.Repeat(0, 4, func(_ int) bool {
			var kb strings.Builder
			writeLowerAlphaNum(&kb, s, 1, 8)
			k := kb.String()
			vals := make([]string, 0, 3)
			s.Repeat(1, 3, func(_ int) bool {
				vals = append(vals, s.Draw(valGen))
				return true
			})
			out[k] = vals
			return true
		})
		return out
	})
}

// JSONRawMessage generates valid RFC 8259 encoding/json.RawMessage documents up to maxDepth
// nesting levels. An all-zero tape produces json.RawMessage("null").
func JSONRawMessage(maxDepth int) homun.Gen[jsonv1.RawMessage] {
	return JSONValue(maxDepth).Map(func(b []byte) jsonv1.RawMessage {
		return jsonv1.RawMessage(b)
	})
}

// JSONTextValue generates valid RFC 8259 encoding/json/jsontext.Value documents up to maxDepth
// nesting levels using Go 1.27's encoding/json/v2 jsontext package.
// An all-zero tape produces jsontext.Value("null").
func JSONTextValue(maxDepth int) homun.Gen[jsontext.Value] {
	return JSONValue(maxDepth).Map(func(b []byte) jsontext.Value {
		return jsontext.Value(b)
	})
}

// NetIP generates valid 4-byte IPv4 (choice 0) and 16-byte IPv6 (choice 1) net.IP values.
// An all-zero tape produces 0.0.0.0 (4 zero bytes); each draw returns a fresh net.IP slice.
func NetIP() homun.Gen[net.IP] {
	addrGen := IPAddr()
	return homun.Custom(func(s *homun.Source) net.IP {
		addr := s.Draw(addrGen)
		if addr.Is4() {
			a4 := addr.As4()
			ip := make(net.IP, net.IPv4len)
			copy(ip, a4[:])
			return ip
		}
		a16 := addr.As16()
		ip := make(net.IP, net.IPv6len)
		copy(ip, a16[:])
		return ip
	})
}

// NetIPNet generates valid canonical IPv4 and IPv6 *net.IPNet CIDR blocks (masked so
// ipNet.Contains(ipNet.IP) is always true).
// An all-zero tape produces 0.0.0.0/0; each draw returns a fresh *net.IPNet.
func NetIPNet() homun.Gen[*net.IPNet] {
	pfxGen := IPPrefix()
	return homun.Custom(func(s *homun.Source) *net.IPNet {
		p := s.Draw(pfxGen).Masked()
		addr := p.Addr()
		bits := p.Bits()
		if addr.Is4() {
			a4 := addr.As4()
			ip := make(net.IP, net.IPv4len)
			copy(ip, a4[:])
			return &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, 32)}
		}
		a16 := addr.As16()
		ip := make(net.IP, net.IPv6len)
		copy(ip, a16[:])
		return &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, 128)}
	})
}

var macByteEdges = []uint64{0x00, 0x01, 0xfe, 0xff}

// MACAddr generates valid IEEE 802 MAC-48 (6-byte, choice 0) and EUI-64 (8-byte, choice 1)
// net.HardwareAddr values guaranteed to round-trip through net.ParseMAC.
// An all-zero tape produces 00:00:00:00:00:00.
func MACAddr() homun.Gen[net.HardwareAddr] {
	return homun.Custom(func(s *homun.Source) net.HardwareAddr {
		n := 6
		if s.DrawBool(0.15) {
			n = 8
		}
		hw := make(net.HardwareAddr, n)
		for i := range hw {
			hw[i] = byte(s.DrawBiasedEdges(255, 0.20, macByteEdges))
		}
		return hw
	})
}

const (
	fsSegStart = "abcdefghijklmnopqrstuvwxyz0123456789"
	fsSegBody  = "abcdefghijklmnopqrstuvwxyz0123456789._-"
)

// FSPath generates slash-separated relative paths up to maxDepth segments that always satisfy
// io/fs.ValidPath (no leading/trailing/empty segments, no "." or ".." path traversal).
// maxDepth must be in [1, 32]. An all-zero tape produces ".".
func FSPath(maxDepth int) homun.Gen[string] {
	if maxDepth < 1 || maxDepth > 32 {
		panic(fmt.Sprintf("gen.FSPath: maxDepth (%d) must be in [1, 32]", maxDepth))
	}
	return homun.Custom(func(s *homun.Source) string {
		if !s.DrawBool(0.85) {
			return "."
		}
		var sb strings.Builder
		s.Repeat(1, maxDepth, func(i int) bool {
			if i > 0 {
				sb.WriteByte('/')
			}
			s.Repeat(1, 10, func(j int) bool {
				if j == 0 {
					sb.WriteByte(fsSegStart[s.DrawUint64(uint64(len(fsSegStart)-1))])
				} else {
					sb.WriteByte(fsSegBody[s.DrawUint64(uint64(len(fsSegBody)-1))])
				}
				return true
			})
			return true
		})
		return sb.String()
	})
}

var fileModeEdges = []uint64{0o000, 0o400, 0o444, 0o600, 0o644, 0o700, 0o755, 0o777}

// FileMode generates Unix permission io/fs.FileMode values in [0o000, 0o777], edge-biased
// toward common permission bits {0000, 0400, 0444, 0600, 0644, 0700, 0755, 0777}.
// An all-zero tape produces fs.FileMode(0).
func FileMode() homun.Gen[fs.FileMode] {
	return homun.Custom(func(s *homun.Source) fs.FileMode {
		return fs.FileMode(s.DrawBiasedEdges(0o777, 0.35, fileModeEdges))
	})
}

var httpMethods = []string{
	http.MethodGet,
	http.MethodHead,
	http.MethodPost,
	http.MethodPut,
	http.MethodPatch,
	http.MethodDelete,
	http.MethodOptions,
}

// HTTPMethod generates standard RFC 9110 HTTP request methods (GET, HEAD, POST, PUT, PATCH,
// DELETE, OPTIONS). An all-zero tape produces "GET".
func HTTPMethod() homun.Gen[string] {
	return OneOf(httpMethods...)
}

var commonHTTPHeaders = []string{
	"Accept",
	"Authorization",
	"Cache-Control",
	"Content-Type",
	"User-Agent",
	"X-Request-Id",
}

const httpFieldValueChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~:/?#@!$&'()*+,;="

// HTTPHeader generates canonicalized net/http.Header maps (0..5 keys, 1..3 RFC 7230-safe
// printable ASCII values per key, no CR/LF). An all-zero tape produces an empty http.Header{}.
func HTTPHeader() homun.Gen[http.Header] {
	return homun.Custom(func(s *homun.Source) http.Header {
		h := make(http.Header)
		s.Repeat(0, 5, func(_ int) bool {
			var key string
			if s.DrawBool(0.5) {
				var kb strings.Builder
				kb.WriteString("X-")
				writeLowerAlphaNum(&kb, s, 1, 8)
				key = http.CanonicalHeaderKey(kb.String())
			} else {
				key = commonHTTPHeaders[s.DrawUint64(uint64(len(commonHTTPHeaders)-1))]
			}
			vals := make([]string, 0, 3)
			s.Repeat(1, 3, func(_ int) bool {
				var vb strings.Builder
				s.Repeat(1, 16, func(_ int) bool {
					vb.WriteByte(httpFieldValueChars[s.DrawUint64(uint64(len(httpFieldValueChars)-1))])
					return true
				})
				vals = append(vals, vb.String())
				return true
			})
			h[key] = vals
			return true
		})
		return h
	})
}

const (
	cookieNameChars  = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-"
	cookieValueChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-!#$%&'*+/:<=>?@^`|~"
)

var cookieSameSites = []http.SameSite{
	http.SameSiteDefaultMode,
	http.SameSiteLaxMode,
	http.SameSiteStrictMode,
	http.SameSiteNoneMode,
}

// HTTPCookie generates valid *net/http.Cookie values (RFC 6265 token Name, cookie-octet Value,
// optional Path, MaxAge, Secure, HttpOnly, SameSite) guaranteed to pass c.Valid() == nil.
// An all-zero tape produces &http.Cookie{Name: "a"}.
func HTTPCookie() homun.Gen[*http.Cookie] {
	maxAgeGen := IntRange(-1, 86400)
	return homun.Custom(func(s *homun.Source) *http.Cookie {
		var nb strings.Builder
		s.Repeat(1, 12, func(_ int) bool {
			nb.WriteByte(cookieNameChars[s.DrawUint64(uint64(len(cookieNameChars)-1))])
			return true
		})
		var vb strings.Builder
		s.Repeat(0, 16, func(_ int) bool {
			vb.WriteByte(cookieValueChars[s.DrawUint64(uint64(len(cookieValueChars)-1))])
			return true
		})
		c := &http.Cookie{
			Name:  nb.String(),
			Value: vb.String(),
		}
		if s.DrawBool(0.4) {
			var pb strings.Builder
			pb.WriteByte('/')
			s.Repeat(0, 2, func(i int) bool {
				if i > 0 {
					pb.WriteByte('/')
				}
				writeLowerAlphaNum(&pb, s, 1, 8)
				return true
			})
			c.Path = pb.String()
		}
		if s.DrawBool(0.3) {
			c.MaxAge = s.Draw(maxAgeGen)
		}
		c.Secure = s.DrawBool(0.3)
		c.HttpOnly = s.DrawBool(0.3)
		c.SameSite = cookieSameSites[s.DrawUint64(uint64(len(cookieSameSites)-1))]
		return c
	})
}

const emailLocalMidChars = "abcdefghijklmnopqrstuvwxyz0123456789._+-"

// Email generates valid RFC 5322 email addresses (local@domain.tld) guaranteed to parse
// cleanly via net/mail.ParseAddress. An all-zero tape produces "a@a.com".
func Email() homun.Gen[string] {
	return homun.Custom(func(s *homun.Source) string {
		var sb strings.Builder
		sb.Grow(24)
		// Local part: starts with [a-z], optional middle chars avoiding consecutive dots,
		// ends with [a-z0-9] when length > 1 so trailing '.' never occurs.
		sb.WriteByte(lowerAlpha[s.DrawUint64(uint64(len(lowerAlpha)-1))])
		prevDot := false
		s.Repeat(0, 10, func(_ int) bool {
			ch := emailLocalMidChars[s.DrawUint64(uint64(len(emailLocalMidChars)-1))]
			if ch == '.' && prevDot {
				ch = 'a'
			}
			prevDot = ch == '.'
			sb.WriteByte(ch)
			return true
		})
		if prevDot {
			sb.WriteByte(lowerAlpha[s.DrawUint64(uint64(len(lowerAlpha)-1))])
		}
		sb.WriteByte('@')
		s.Repeat(1, 3, func(i int) bool {
			if i > 0 {
				sb.WriteByte('.')
			}
			writeLowerAlphaNum(&sb, s, 1, 8)
			return true
		})
		sb.WriteByte('.')
		sb.WriteString(urlTLDs[s.DrawUint64(uint64(len(urlTLDs)-1))])
		return sb.String()
	})
}

// MailAddress generates valid *net/mail.Address values (optional ASCII display name + valid
// email address) guaranteed to round-trip cleanly via mail.ParseAddress(a.String()).
// An all-zero tape produces &mail.Address{Address: "a@a.com"}.
func MailAddress() homun.Gen[*mail.Address] {
	emailGen := Email()
	return homun.Custom(func(s *homun.Source) *mail.Address {
		var name string
		if s.DrawBool(0.4) {
			var nb strings.Builder
			s.Repeat(1, 2, func(i int) bool {
				if i > 0 {
					nb.WriteByte(' ')
				}
				writeLowerAlphaNum(&nb, s, 1, 8)
				return true
			})
			name = nb.String()
		}
		return &mail.Address{
			Name:    name,
			Address: s.Draw(emailGen),
		}
	})
}

var (
	timeZoneTableOnce sync.Once
	timeZoneTable     [105]*time.Location // q in [-48..56] -> q+48
)

func fixedTimeZone(q int) *time.Location {
	if q == 0 {
		return time.UTC
	}
	timeZoneTableOnce.Do(func() {
		for qi := -48; qi <= 56; qi++ {
			if qi == 0 {
				timeZoneTable[qi+48] = time.UTC
				continue
			}
			offsetSec := qi * 15 * 60
			sign := '+'
			absMin := qi * 15
			if absMin < 0 {
				sign = '-'
				absMin = -absMin
			}
			name := fmt.Sprintf("UTC%c%02d:%02d", sign, absMin/60, absMin%60)
			timeZoneTable[qi+48] = time.FixedZone(name, offsetSec)
		}
	})
	return timeZoneTable[q+48]
}

// TimeZone generates *time.Location values covering UTC (choice 0) and fixed UTC offsets in
// 15-minute increments from UTC-12:00 to UTC+14:00 without requiring external OS tzdata.
// An all-zero tape produces time.UTC.
func TimeZone() homun.Gen[*time.Location] {
	quarterGen := IntRange(-48, 56) // -12h00m .. +14h00m in 15-minute steps
	return homun.Custom(func(s *homun.Source) *time.Location {
		if !s.DrawBool(0.6) {
			return time.UTC
		}
		return fixedTimeZone(s.Draw(quarterGen))
	})
}

// TimeWithZone generates time.Time values whose instant lies strictly within [minTime, maxTime]
// with a location drawn from TimeZone (UTC and fixed offsets from -12:00 to +14:00).
// An all-zero tape produces minTime.UTC().
func TimeWithZone(minTime, maxTime time.Time) homun.Gen[time.Time] {
	tGen := Time(minTime, maxTime)
	tzGen := TimeZone()
	return homun.Custom(func(s *homun.Source) time.Time {
		return s.Draw(tGen).In(s.Draw(tzGen))
	})
}
