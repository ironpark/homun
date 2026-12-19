// Package replaytoken parses and validates homun v1: replay tokens across CLI subcommands and UI.
package replaytoken

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Status classifies a candidate replay token conservatively.
type Status int

const (
	StatusValid Status = iota
	StatusCorruptV1
	StatusUnknownVersion
	StatusForeign
	StatusTooManyChoices
)

// ParseOptions controls validation strictness and optional value decoding.
type ParseOptions struct {
	// MaxChoices, if > 0, classifies v1 tokens with choice count > MaxChoices as StatusTooManyChoices.
	MaxChoices int
	// StrictHexLen enforces exact 8-hex prop hash and 16-hex schema hash lengths.
	StrictHexLen bool
	// DecodeValues populates Token.Values when Status == StatusValid.
	DecodeValues bool
}

// Token holds the parsed classification, metadata, and optional choice values of a replay token.
type Token struct {
	Status        Status
	Raw           string
	Version       string
	PropHash      uint32
	PropHashHex   string
	Count         int
	SchemaHash    uint64
	SchemaHashHex string
	Canonical     string
	Values        []uint64
	Reason        string
}

// Parse classifies and validates a homun replay token string.
func Parse(raw string, opts ParseOptions) Token {
	s := strings.TrimSpace(raw)
	if s == "" {
		return Token{Status: StatusForeign, Reason: "empty file (not a v1 replay token)"}
	}
	prefix, _, hasColon := strings.Cut(s, ":")
	if hasColon && len(prefix) >= 2 && prefix[0] == 'v' && isAllDigits(prefix[1:]) && prefix != "v1" {
		return Token{
			Status:  StatusUnknownVersion,
			Version: prefix,
			Reason:  fmt.Sprintf("unsupported future/unknown replay version %q", prefix),
		}
	}
	if !strings.HasPrefix(s, "v1:") {
		return Token{
			Status: StatusForeign,
			Reason: "not a homun v1 replay token",
		}
	}

	parts := strings.Split(s, ":")
	if len(parts) != 5 {
		return Token{
			Status: StatusCorruptV1,
			Reason: fmt.Sprintf("expected 5 colon-separated fields, got %d", len(parts)),
		}
	}
	if opts.StrictHexLen && len(parts[1]) != 8 {
		return Token{
			Status: StatusCorruptV1,
			Reason: fmt.Sprintf("invalid prop hash length %q", parts[1]),
		}
	}
	ph, err := strconv.ParseUint(parts[1], 16, 32)
	if err != nil {
		return Token{Status: StatusCorruptV1, Reason: fmt.Sprintf("invalid prop hash: %v", err)}
	}
	count, err := strconv.Atoi(parts[2])
	if err != nil || count < 0 {
		return Token{Status: StatusCorruptV1, Reason: fmt.Sprintf("invalid choice count %q", parts[2])}
	}
	if opts.MaxChoices > 0 && count > opts.MaxChoices {
		return Token{
			Status: StatusTooManyChoices,
			Reason: fmt.Sprintf("choice count %d exceeds default limit %d", count, opts.MaxChoices),
		}
	}
	if opts.StrictHexLen && len(parts[3]) != 16 {
		return Token{
			Status: StatusCorruptV1,
			Reason: fmt.Sprintf("invalid schema hash length %q", parts[3]),
		}
	}
	sh, err := strconv.ParseUint(parts[3], 16, 64)
	if err != nil {
		return Token{Status: StatusCorruptV1, Reason: fmt.Sprintf("invalid schema hash: %v", err)}
	}
	const maxChoicesBeforeHexOverflow = math.MaxInt64 / (binary.MaxVarintLen64 * 2)
	if int64(count) <= maxChoicesBeforeHexOverflow {
		maxHexLen := int64(count) * binary.MaxVarintLen64 * 2
		if int64(len(parts[4])) > maxHexLen {
			return Token{
				Status: StatusCorruptV1,
				Reason: fmt.Sprintf("payload hex length %d exceeds max %d for %d choices", len(parts[4]), maxHexLen, count),
			}
		}
	}
	payload, err := hex.DecodeString(parts[4])
	if err != nil {
		return Token{Status: StatusCorruptV1, Reason: fmt.Sprintf("invalid payload hex: %v", err)}
	}
	// Every encoded uvarint consumes at least 1 byte, so count cannot exceed len(payload).
	if count > len(payload) {
		return Token{
			Status: StatusCorruptV1,
			Reason: fmt.Sprintf("choice count %d exceeds payload byte length %d", count, len(payload)),
		}
	}

	var vals []uint64
	if opts.DecodeValues {
		vals = make([]uint64, 0, min(count, 1024))
	}
	pos := 0
	for i := range count {
		if pos >= len(payload) {
			return Token{
				Status: StatusCorruptV1,
				Reason: fmt.Sprintf("truncated payload (got %d of %d choices)", i, count),
			}
		}
		v, n := binary.Uvarint(payload[pos:])
		if n <= 0 {
			return Token{
				Status: StatusCorruptV1,
				Reason: fmt.Sprintf("corrupted varint at choice %d", i),
			}
		}
		if opts.DecodeValues {
			vals = append(vals, v)
		}
		pos += n
	}
	if pos != len(payload) {
		return Token{
			Status: StatusCorruptV1,
			Reason: fmt.Sprintf("trailing bytes in payload (%d unread)", len(payload)-pos),
		}
	}

	propHex := fmt.Sprintf("%08x", uint32(ph))
	schemaHex := fmt.Sprintf("%016x", sh)
	canonical := fmt.Sprintf("v1:%s:%d:%s:%s", propHex, count, schemaHex, hex.EncodeToString(payload))
	return Token{
		Status:        StatusValid,
		Raw:           s,
		Version:       "v1",
		PropHash:      uint32(ph),
		PropHashHex:   propHex,
		Count:         count,
		SchemaHash:    sh,
		SchemaHashHex: schemaHex,
		Canonical:     canonical,
		Values:        vals,
	}
}

func isAllDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}
