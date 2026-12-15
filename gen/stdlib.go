package gen

import (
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
