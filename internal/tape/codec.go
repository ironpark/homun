package tape

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"math/bits"
	"strconv"
	"strings"
)

const replayVersion = "v1"

// ErrTooManyChoices is wrapped by DecodeReplay when a valid replay token exceeds maxDraws.
var ErrTooManyChoices = errors.New("replay choice count exceeds maxDraws")

// ReplayData holds a decoded Replay header and raw choice sequence.
type ReplayData struct {
	Version    string
	PropHash   uint32
	Count      int
	SchemaHash uint64
	Values     []uint64
}

// PropHash returns a short deterministic hash of a test/property name.
func PropHash(name string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	return h.Sum32()
}

// SchemaHash computes an FNV-1a 64-bit digest of choice Max bounds and span structure
// (including top-level SpanLabel names to help catch swapped fields of the same range).
func SchemaHash(choices []Choice, spans []Span) uint64 {
	h := fnv.New64a()
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(len(choices)))
	_, _ = h.Write(buf[:])
	for _, c := range choices {
		binary.LittleEndian.PutUint64(buf[:], c.Max)
		_, _ = h.Write(buf[:])
	}
	binary.LittleEndian.PutUint64(buf[:], uint64(len(spans)))
	_, _ = h.Write(buf[:])
	for _, sp := range spans {
		_, _ = h.Write([]byte{byte(sp.Kind)})
		binary.LittleEndian.PutUint64(buf[:], uint64(sp.Start))
		_, _ = h.Write(buf[:])
		binary.LittleEndian.PutUint64(buf[:], uint64(sp.End))
		_, _ = h.Write(buf[:])
		binary.LittleEndian.PutUint64(buf[:], uint64(sp.Parent))
		_, _ = h.Write(buf[:])
		binary.LittleEndian.PutUint64(buf[:], uint64(len(sp.Label)))
		_, _ = h.Write(buf[:])
		_, _ = h.Write([]byte(sp.Label))
	}
	return h.Sum64()
}

// EncodeReplay serializes a canonical tape into a compact single-line replay string:
// v1:<propHash8>:<count>:<schemaHash16>:<varint-hex>
func EncodeReplay(propName string, choices []Choice, spans []Span) string {
	var raw []byte
	var tmp [binary.MaxVarintLen64]byte
	for _, c := range choices {
		n := binary.PutUvarint(tmp[:], c.Value)
		raw = append(raw, tmp[:n]...)
	}
	return fmt.Sprintf("%s:%08x:%d:%016x:%s",
		replayVersion,
		PropHash(propName),
		len(choices),
		SchemaHash(choices, spans),
		hex.EncodeToString(raw),
	)
}

// PeekReplayPropHash extracts the 32-bit PropHash from a v1 replay token header
// without enforcing maxDraws or decoding the choice payload. Returns (0, false) if
// the header is malformed or has an unsupported version.
func PeekReplayPropHash(encoded string) (uint32, bool) {
	parts := strings.Split(strings.TrimSpace(encoded), ":")
	if len(parts) != 5 || parts[0] != replayVersion || len(parts[1]) != 8 {
		return 0, false
	}
	v, err := strconv.ParseUint(parts[1], 16, 32)
	if err != nil {
		return 0, false
	}
	return uint32(v), true
}

// DecodeReplay parses a single-line replay string produced by EncodeReplay.
// maxDraws caps the allowed choice count (defaults to DefaultMaxDraws if <= 0).
func DecodeReplay(encoded string, maxDraws int) (ReplayData, error) {
	if maxDraws <= 0 {
		maxDraws = DefaultMaxDraws
	}
	parts := strings.Split(strings.TrimSpace(encoded), ":")
	if len(parts) != 5 {
		return ReplayData{}, fmt.Errorf("homun: invalid replay format (expected 5 colon-separated fields)")
	}
	if parts[0] != replayVersion {
		return ReplayData{}, fmt.Errorf("homun: unsupported replay version %q (want %q)", parts[0], replayVersion)
	}
	ph, err := strconv.ParseUint(parts[1], 16, 32)
	if err != nil {
		return ReplayData{}, fmt.Errorf("homun: invalid replay prop hash: %w", err)
	}
	count, err := strconv.Atoi(parts[2])
	if err != nil || count < 0 {
		return ReplayData{}, fmt.Errorf("homun: invalid replay choice count %q", parts[2])
	}
	if count > maxDraws {
		return ReplayData{}, fmt.Errorf("homun: %w: %d > %d", ErrTooManyChoices, count, maxDraws)
	}
	sh, err := strconv.ParseUint(parts[3], 16, 64)
	if err != nil {
		return ReplayData{}, fmt.Errorf("homun: invalid replay schema hash: %w", err)
	}
	maxHexLen := int64(count) * binary.MaxVarintLen64 * 2
	if int64(len(parts[4])) > maxHexLen {
		return ReplayData{}, fmt.Errorf("homun: replay payload too large for %d choices (%d hex chars > max %d)", count, len(parts[4]), maxHexLen)
	}
	raw, err := hex.DecodeString(parts[4])
	if err != nil {
		return ReplayData{}, fmt.Errorf("homun: invalid replay payload hex: %w", err)
	}

	vals := make([]uint64, 0, min(count, 1024))
	pos := 0
	for len(vals) < count {
		if pos >= len(raw) {
			return ReplayData{}, fmt.Errorf("homun: truncated replay payload (got %d of %d choices)", len(vals), count)
		}
		v, n := binary.Uvarint(raw[pos:])
		if n <= 0 {
			return ReplayData{}, fmt.Errorf("homun: corrupted varint at choice %d", len(vals))
		}
		vals = append(vals, v)
		pos += n
	}
	if pos != len(raw) {
		return ReplayData{}, fmt.Errorf("homun: trailing bytes in replay payload (%d unread)", len(raw)-pos)
	}
	return ReplayData{
		Version:    parts[0],
		PropHash:   uint32(ph),
		Count:      count,
		SchemaHash: sh,
		Values:     vals,
	}, nil
}

// EncodeFuzzBytes encodes a valid Choice slice into bytes such that ModeFuzz
// decodes the exact same choice values: decode(encode(validTape)) == validTape.
func EncodeFuzzBytes(choices []Choice) []byte {
	var out []byte
	for _, c := range choices {
		if c.Max == 0 {
			continue
		}
		nbytes := 8
		if c.Max != math.MaxUint64 {
			nbytes = (bits.Len64(c.Max) + 7) / 8
		}
		v := c.Value
		for range nbytes {
			out = append(out, byte(v))
			v >>= 8
		}
	}
	return out
}
