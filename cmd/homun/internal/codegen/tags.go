package codegen

import (
	"fmt"
	"go/token"
	"strconv"
	"strings"
)

// FieldTag holds parsed v1 `homun:"..."` struct tag constraints.
// Supported keys: `-`, `min`, `max`, `min_len`, `max_len`, `custom`.
type FieldTag struct {
	Ignore    bool
	HasMin    bool
	MinRaw    string
	HasMax    bool
	MaxRaw    string
	HasMinLen bool
	MinLen    int
	HasMaxLen bool
	MaxLen    int
	Custom    string
}

// ParseFieldTag parses and validates a v1 homun struct tag value.
func ParseFieldTag(raw string) (FieldTag, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return FieldTag{}, nil
	}
	if raw == "-" {
		return FieldTag{Ignore: true}, nil
	}

	var ft FieldTag
	seen := make(map[string]bool)
	parts := strings.Split(raw, ",")
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return FieldTag{}, fmt.Errorf("empty tag segment in %q", raw)
		}
		if part == "-" {
			return FieldTag{}, fmt.Errorf("ignore marker '-' cannot be combined with other options in %q", raw)
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			return FieldTag{}, fmt.Errorf("expected key=value in homun tag segment %q", part)
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if v == "" {
			return FieldTag{}, fmt.Errorf("empty value for key %q in homun tag", k)
		}
		if seen[k] {
			return FieldTag{}, fmt.Errorf("duplicate homun tag key %q in %q", k, raw)
		}
		seen[k] = true

		switch k {
		case "min":
			ft.HasMin = true
			ft.MinRaw = v
		case "max":
			ft.HasMax = true
			ft.MaxRaw = v
		case "min_len":
			n, err := strconv.Atoi(strings.ReplaceAll(v, "_", ""))
			if err != nil || n < 0 {
				return FieldTag{}, fmt.Errorf("invalid min_len %q (must be non-negative int)", v)
			}
			ft.HasMinLen = true
			ft.MinLen = n
		case "max_len":
			n, err := strconv.Atoi(strings.ReplaceAll(v, "_", ""))
			if err != nil || n < 0 {
				return FieldTag{}, fmt.Errorf("invalid max_len %q (must be non-negative int)", v)
			}
			ft.HasMaxLen = true
			ft.MaxLen = n
		case "custom":
			if !token.IsIdentifier(v) {
				return FieldTag{}, fmt.Errorf("invalid custom generator %q (must be a local Go function identifier)", v)
			}
			ft.Custom = v
		default:
			return FieldTag{}, fmt.Errorf("unsupported homun tag key %q (v1 supports: -, min, max, min_len, max_len, custom)", k)
		}
	}

	if ft.HasMinLen && ft.HasMaxLen && ft.MinLen > ft.MaxLen {
		return FieldTag{}, fmt.Errorf("min_len (%d) > max_len (%d)", ft.MinLen, ft.MaxLen)
	}
	return ft, nil
}
