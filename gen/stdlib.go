package gen

import (
	"encoding/binary"
	"fmt"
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
