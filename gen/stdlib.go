package gen

import (
	"encoding/binary"
	"encoding/json/v2"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/ironpark/homun"
)

// UUIDv4 deterministically generates RFC 9562 version 4 UUIDs using Go 1.27's standard uuid package.
// An all-zero tape produces a valid v4 UUID (00000000-0000-4000-8000-000000000000).
func UUIDv4() homun.Gen[uuid.UUID] {
	return homun.Custom(func(s *homun.Source) uuid.UUID {
		var b [16]byte
		for i := range b {
			b[i] = byte(s.DrawUint64(255))
		}
		b[6] = (b[6] & 0x0f) | 0x40 // RFC 9562 version 4
		b[8] = (b[8] & 0x3f) | 0x80 // RFC 9562 variant 10xx
		return uuid.UUID(b)
	})
}

// UUIDv7 deterministically generates RFC 9562 version 7 (time-ordered) UUIDs using Go 1.27's
// standard uuid package. Rank 0 produces a valid v7 UUID at Unix timestamp 0.
func UUIDv7() homun.Gen[uuid.UUID] {
	const maxTimestamp48 = (uint64(1) << 48) - 1
	return homun.Custom(func(s *homun.Source) uuid.UUID {
		var b [16]byte
		ts := s.DrawBiasedUint64(maxTimestamp48, 0.1)
		var tsBuf [8]byte
		binary.BigEndian.PutUint64(tsBuf[:], ts)
		copy(b[0:6], tsBuf[2:8])
		for i := 6; i < 16; i++ {
			b[i] = byte(s.DrawUint64(255))
		}
		b[6] = (b[6] & 0x0f) | 0x70 // RFC 9562 version 7
		b[8] = (b[8] & 0x3f) | 0x80 // RFC 9562 variant 10xx
		return uuid.UUID(b)
	})
}

// Duration generates time.Duration values in the closed interval [minDur, maxDur],
// shrinking toward 0 when 0 is within the range.
func Duration(minDur, maxDur time.Duration) homun.Gen[time.Duration] {
	return IntRange(minDur, maxDur)
}

// Time generates UTC time.Time values strictly within the closed interval [minTime, maxTime]
// at full nanosecond resolution without int64 overflow (safe for zero time.Time{} and far-future years).
// Seconds are sampled uniformly across the range (with boundary biasing) and shrink toward minTime.
func Time(minTime, maxTime time.Time) homun.Gen[time.Time] {
	lo := minTime.UTC()
	hi := maxTime.UTC()
	if lo.After(hi) {
		panic(fmt.Sprintf("gen.Time: min (%s) > max (%s)", lo, hi))
	}
	if lo.Equal(hi) {
		return homun.Custom(func(_ *homun.Source) time.Time {
			return lo
		})
	}

	loSec := lo.Unix()
	hiSec := hi.Unix()
	loNS := lo.Nanosecond()
	hiNS := hi.Nanosecond()
	secSpan := uint64(hiSec) - uint64(loSec)

	return homun.Custom(func(s *homun.Source) time.Time {
		var sec int64
		if secSpan == 0 {
			sec = loSec
		} else {
			// Draw seconds uniformly across [loSec, hiSec] (avoiding log-uniform clumping at loSec)
			// while still sampling boundaries {0, span} cleanly via choice-space edges.
			var rank uint64
			if s.DrawBool(0.10) {
				// Boundary pick: 0 -> loSec, 1 -> hiSec.
				if s.DrawBool(0.5) {
					rank = secSpan
				}
			} else {
				rank = s.DrawUint64(secSpan)
			}
			sec = int64(uint64(loSec) + rank)
		}

		nsMin := 0
		nsMax := 999_999_999
		if sec == loSec {
			nsMin = loNS
		}
		if sec == hiSec {
			nsMax = hiNS
		}
		var ns int
		if nsMin == nsMax {
			ns = nsMin
		} else {
			ns = nsMin + int(s.DrawBiasedUint64(uint64(nsMax-nsMin), 0.1))
		}
		return time.Unix(sec, int64(ns)).UTC()
	})
}

var ipOctetEdges = []uint64{0, 1, 127, 255}

// IPAddr generates valid IPv4 (choice 0) and IPv6 (choice 1) netip.Addr values,
// edge-biasing octets toward {0, 1, 127, 255} in Check mode.
// An all-zero tape produces IPv4 0.0.0.0; shrinking prefers IPv4 over IPv6 and smaller octets.
func IPAddr() homun.Gen[netip.Addr] {
	return homun.Custom(func(s *homun.Source) netip.Addr {
		if s.DrawBool(0.35) {
			var b [16]byte
			for i := range b {
				b[i] = byte(s.DrawBiasedEdges(255, 0.2, ipOctetEdges))
			}
			return netip.AddrFrom16(b)
		}
		var b [4]byte
		for i := range b {
			b[i] = byte(s.DrawBiasedEdges(255, 0.2, ipOctetEdges))
		}
		return netip.AddrFrom4(b)
	})
}

var (
	ipv4PrefixBitEdges = []uint64{0, 8, 16, 24, 32}
	ipv6PrefixBitEdges = []uint64{0, 32, 48, 64, 128}
	portEdges          = []uint64{0, 80, 443, 8080, 65535}
)

// IPPrefix generates valid IPv4 (/0../32) and IPv6 (/0../128) netip.Prefix CIDR values
// (zone-free, matching IPAddr). Generated prefixes may retain non-zero host bits (e.g.
// 192.168.1.5/24) to exercise CIDR-normalization code; call p.Masked() when canonical
// network prefixes are required.
// An all-zero tape produces 0.0.0.0/0; shrinking prefers IPv4 and smaller prefix lengths.
func IPPrefix() homun.Gen[netip.Prefix] {
	addrGen := IPAddr()
	return homun.Custom(func(s *homun.Source) netip.Prefix {
		addr := s.Draw(addrGen)
		if addr.Is4() {
			bits := int(s.DrawUniformEdges(32, 0.25, ipv4PrefixBitEdges))
			return netip.PrefixFrom(addr, bits)
		}
		bits := int(s.DrawUniformEdges(128, 0.25, ipv6PrefixBitEdges))
		return netip.PrefixFrom(addr, bits)
	})
}

// AddrPort generates valid IPv4 and IPv6 netip.AddrPort values with ports in [0, 65535]
// (edge-biased toward {0, 80, 443, 8080, 65535} in Check mode).
// An all-zero tape produces 0.0.0.0:0.
func AddrPort() homun.Gen[netip.AddrPort] {
	addrGen := IPAddr()
	return homun.Custom(func(s *homun.Source) netip.AddrPort {
		addr := s.Draw(addrGen)
		port := uint16(s.DrawBiasedEdges(65535, 0.20, portEdges))
		return netip.AddrPortFrom(addr, port)
	})
}

var (
	urlSchemes = []string{"http", "https"}
	urlTLDs    = []string{"com", "org", "net", "io", "dev", "example"}
)

const (
	lowerAlpha   = "abcdefghijklmnopqrstuvwxyz"
	urlLabelBody = "abcdefghijklmnopqrstuvwxyz0123456789"
)

func drawLowerAlphaNum(s *homun.Source, minLen, maxLen int) string {
	var sb strings.Builder
	sb.Grow(minLen)
	s.Repeat(minLen, maxLen, func(i int) bool {
		if i == 0 {
			sb.WriteByte(lowerAlpha[s.DrawUint64(uint64(len(lowerAlpha)-1))])
		} else {
			sb.WriteByte(urlLabelBody[s.DrawUint64(uint64(len(urlLabelBody)-1))])
		}
		return true
	})
	return sb.String()
}

// URL generates a simple RFC 3986 http/https URL subset (scheme, lowercase DNS host,
// optional port, path segments, and query parameters) that parses cleanly via net/url.Parse.
// An all-zero tape produces the minimal valid URL "http://a.com".
func URL() homun.Gen[string] {
	return homun.Custom(func(s *homun.Source) string {
		var sb strings.Builder
		sb.WriteString(urlSchemes[s.DrawUint64(uint64(len(urlSchemes)-1))])
		sb.WriteString("://")

		// Host: 1..3 DNS labels + TLD.
		firstLabel := true
		s.Repeat(1, 3, func(_ int) bool {
			if !firstLabel {
				sb.WriteByte('.')
			}
			firstLabel = false
			sb.WriteString(drawLowerAlphaNum(s, 1, 8))
			return true
		})
		sb.WriteByte('.')
		sb.WriteString(urlTLDs[s.DrawUint64(uint64(len(urlTLDs)-1))])

		// Optional port (:1..65535).
		if s.DrawBool(0.25) {
			port := 1 + s.DrawBiasedUint64(65534, 0.1)
			sb.WriteByte(':')
			sb.WriteString(strconv.FormatUint(port, 10))
		}

		// Optional path segments (/seg1/seg2...).
		s.Repeat(0, 3, func(_ int) bool {
			sb.WriteByte('/')
			sb.WriteString(drawLowerAlphaNum(s, 1, 8))
			return true
		})

		// Optional query parameters (?k=v&...).
		firstQuery := true
		s.Repeat(0, 2, func(_ int) bool {
			if firstQuery {
				sb.WriteByte('?')
				firstQuery = false
			} else {
				sb.WriteByte('&')
			}
			sb.WriteString(drawLowerAlphaNum(s, 1, 6))
			sb.WriteByte('=')
			sb.WriteString(drawLowerAlphaNum(s, 1, 6))
			return true
		})

		return sb.String()
	})
}

const maxJSONDepth = 64

// JSONValue generates deterministic, RFC 8259-valid UTF-8 JSON documents up to maxDepth
// nesting levels using Go 1.27's encoding/json/v2 with Deterministic(true) key ordering.
// Leaf values include null, booleans, 53-bit safe integers, finite floats, and UTF-8 strings
// (including quotes, escapes, and multi-byte runes).
//
// maxDepth must be in [0, 64] (values <= 8 are recommended for fast generation because
// compound containers branch up to 4 children per level). An all-zero tape produces []byte("null").
func JSONValue(maxDepth int) homun.Gen[[]byte] {
	if maxDepth < 0 || maxDepth > maxJSONDepth {
		panic(fmt.Sprintf("gen.JSONValue: maxDepth (%d) must be in [0, %d]", maxDepth, maxJSONDepth))
	}
	const maxSafeInt = int64(1)<<53 - 1
	leafGen := homun.Custom(func(s *homun.Source) any {
		switch s.DrawUint64(4) {
		case 0:
			return nil
		case 1:
			return s.DrawBool(0.5)
		case 2:
			return s.Draw(IntRange(-maxSafeInt, maxSafeInt))
		case 3:
			return s.Draw(FloatRange(-1000.0, 1000.0))
		default:
			return s.Draw(StringUTF8(0, 12))
		}
	})

	valGen := Recursive(maxDepth, leafGen, func(sub homun.Gen[any]) homun.Gen[any] {
		return homun.Custom(func(s *homun.Source) any {
			if s.DrawBool(0.5) {
				// JSON object with unique string keys.
				return s.Draw(MapOf(StringAlphaNum(1, 8), sub, 0, 4))
			}
			// JSON array.
			return s.Draw(SliceOf(sub, 0, 4))
		})
	})

	return valGen.Map(func(v any) []byte {
		b, err := json.Marshal(v, json.Deterministic(true))
		if err != nil {
			panic(fmt.Sprintf("gen.JSONValue: unexpected marshal error: %v", err))
		}
		return b
	})
}
