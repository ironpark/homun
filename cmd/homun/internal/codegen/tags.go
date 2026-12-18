package codegen

import (
	"fmt"
	"go/token"
	"reflect"
	"regexp"
	"strconv"
	"strings"
)

// LookupHomunStructTag extracts the `homun:"..."` value from a raw Go struct tag string.
// Unlike plain reflect.StructTag.Lookup, it returns an explicit error when the tag contains
// `homun:"` with invalid Go string quoting/escaping (e.g., `homun:"regex=\d+"` instead of
// `homun:"regex=\\d+"`), preventing constraints from being silently ignored.
func LookupHomunStructTag(structTag string) (string, error) {
	if val, ok := reflect.StructTag(structTag).Lookup("homun"); ok {
		return val, nil
	}
	// Walk Go struct tag key:"value" pairs (mirroring reflect.StructTag.Lookup grammar) so:
	//   - unrelated keys (`myhomun:"\bad"`) are ignored,
	//   - quoted values containing `homun:` (`json:"ends homun:"`) are skipped,
	//   - malformed `homun:"..."` tags even right after another tag (`json:"a"homun:"\bad"`)
	//     are still diagnosed as explicit errors.
	tag := structTag
	for tag != "" {
		// Skip leading spaces/tabs.
		i := 0
		for i < len(tag) && (tag[i] == ' ' || tag[i] == '\t') {
			i++
		}
		tag = tag[i:]
		if tag == "" {
			break
		}
		// Scan key up to ':', space, quote, or DEL/control char.
		i = 0
		for i < len(tag) && tag[i] > ' ' && tag[i] != ':' && tag[i] != '"' && tag[i] != 0x7f {
			i++
		}
		if i == 0 || i+1 >= len(tag) || tag[i] != ':' || tag[i+1] != '"' {
			// Malformed preceding struct tag token; if the remaining unparsed tail contains a
			// `homun:"` tag, fail loudly instead of silently ignoring homun constraints.
			for j := 0; j < len(tag); j++ {
				if strings.HasPrefix(tag[j:], `homun:"`) && (j == 0 || tag[j-1] == ' ' || tag[j-1] == '\t' || tag[j-1] == '"') {
					return "", fmt.Errorf("malformed Go struct tag %q (check quoting/escapes, e.g. use \\\\d inside backtick tags)", structTag)
				}
			}
			break
		}
		key := tag[:i]
		tag = tag[i+1:] // now starts at opening '"'

		// Scan quoted string value (recognizing escaped quotes and backslashes).
		i = 1
		for i < len(tag) && tag[i] != '"' {
			if tag[i] == '\\' {
				i++
			}
			i++
		}
		if key == "homun" {
			return "", fmt.Errorf("malformed Go struct tag %q (check quoting/escapes, e.g. use \\\\d inside backtick tags)", structTag)
		}
		if i >= len(tag) {
			break
		}
		tag = tag[i+1:]
	}
	return "", nil
}

// FieldTag holds parsed `homun:"..."` struct tag constraints.
// Supported keys: `-`, `min`, `max`, `min_len`, `max_len`, `regex`, `oneof`, `custom`.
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
	HasRegex  bool
	Regex     string
	HasOneOf  bool
	OneOf     []string
	Custom    string
}

// HasAnyConstraint reports whether any value/length/pattern constraint key was set on the tag.
func (ft FieldTag) HasAnyConstraint() bool {
	return ft.HasMin || ft.HasMax || ft.HasMinLen || ft.HasMaxLen || ft.HasRegex || ft.HasOneOf
}

// ParseFieldTag parses and validates a `homun:"..."` struct tag value.
func ParseFieldTag(raw string) (FieldTag, error) {
	if strings.TrimSpace(raw) == "" {
		return FieldTag{}, nil
	}
	if strings.TrimSpace(raw) == "-" {
		return FieldTag{Ignore: true}, nil
	}

	parts, err := splitTagSegments(raw)
	if err != nil {
		return FieldTag{}, err
	}

	var ft FieldTag
	seen := make(map[string]bool)
	for _, part := range parts {
		if strings.TrimSpace(part) == "" {
			return FieldTag{}, fmt.Errorf("empty tag segment in %q", raw)
		}
		if strings.TrimSpace(part) == "-" {
			return FieldTag{}, fmt.Errorf("ignore marker '-' cannot be combined with other options in %q", raw)
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			return FieldTag{}, fmt.Errorf("expected key=value in homun tag segment %q (hint: escape literal commas in regex as \\\\,)", strings.TrimSpace(part))
		}
		k = strings.TrimSpace(k)
		if k != "regex" && k != "oneof" {
			v = strings.TrimSpace(v)
		}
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
		case "regex":
			if _, err := regexp.Compile(v); err != nil {
				return FieldTag{}, fmt.Errorf("invalid regex %q: %w", v, err)
			}
			ft.HasRegex = true
			ft.Regex = v
		case "oneof":
			opts := strings.Split(v, "|")
			for i, o := range opts {
				if o == "" {
					return FieldTag{}, fmt.Errorf("empty option at index %d in oneof=%q", i, v)
				}
			}
			ft.HasOneOf = true
			ft.OneOf = opts
		case "custom":
			if !token.IsIdentifier(v) {
				return FieldTag{}, fmt.Errorf("invalid custom generator %q (must be a local Go function identifier)", v)
			}
			ft.Custom = v
		default:
			return FieldTag{}, fmt.Errorf("unsupported homun tag key %q (supports: -, min, max, min_len, max_len, regex, oneof, custom)", k)
		}
	}

	if ft.HasMinLen && ft.HasMaxLen && ft.MinLen > ft.MaxLen {
		return FieldTag{}, fmt.Errorf("min_len (%d) > max_len (%d)", ft.MinLen, ft.MaxLen)
	}
	if ft.Custom != "" && (ft.HasMin || ft.HasMax || ft.HasMinLen || ft.HasMaxLen || ft.HasRegex || ft.HasOneOf) {
		return FieldTag{}, fmt.Errorf("custom cannot be combined with other tag options in %q", raw)
	}
	if ft.HasRegex && (ft.HasMin || ft.HasMax || ft.HasMinLen || ft.HasMaxLen || ft.HasOneOf) {
		return FieldTag{}, fmt.Errorf("regex cannot be combined with min/max/len/oneof in %q", raw)
	}
	if ft.HasOneOf && (ft.HasMin || ft.HasMax || ft.HasMinLen || ft.HasMaxLen) {
		return FieldTag{}, fmt.Errorf("oneof cannot be combined with min/max/len in %q", raw)
	}
	return ft, nil
}

// splitTagSegments splits comma-separated tag segments while keeping commas inside
// regex quantifiers/groups (`{m,n}`, `[...]`, `[[:alpha:],]`, `(...)`, `\Q...\E`) intact
// when parsing a `regex=...` segment, and supporting `\,` for literal commas everywhere.
func splitTagSegments(raw string) ([]string, error) {
	var parts []string
	var cur strings.Builder
	braceDepth := 0
	parenDepth := 0
	inBracket := false
	bracketPos := 0
	var posixDelim byte // ':', '.', or '=' when inside [:...:], [. ... .], [=...=]
	inQuote := false    // inside \Q...\E
	escaped := false
	hasEq := false
	isRegex := false

	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if inQuote {
			if ch == '\\' && i+1 < len(raw) && raw[i+1] == 'E' {
				cur.WriteString(`\E`)
				i++
				inQuote = false
				continue
			}
			cur.WriteByte(ch)
			continue
		}
		if escaped {
			if ch == ',' {
				cur.WriteByte(',')
			} else if ch == 'Q' && isRegex {
				cur.WriteString(`\Q`)
				inQuote = true
			} else {
				cur.WriteByte('\\')
				cur.WriteByte(ch)
			}
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if inBracket {
			if posixDelim != 0 {
				if ch == posixDelim && i+1 < len(raw) && raw[i+1] == ']' {
					cur.WriteByte(ch)
					cur.WriteByte(']')
					i++
					posixDelim = 0
					continue
				}
				cur.WriteByte(ch)
				continue
			}
			if ch == '[' && i+1 < len(raw) && (raw[i+1] == ':' || raw[i+1] == '.' || raw[i+1] == '=') {
				posixDelim = raw[i+1]
				cur.WriteByte(ch)
				cur.WriteByte(posixDelim)
				i++
				continue
			}
			if ch == ']' && !(bracketPos == 0 || (bracketPos == 1 && raw[i-1] == '^')) {
				inBracket = false
			}
			bracketPos++
			cur.WriteByte(ch)
			continue
		}
		if !hasEq && ch == '=' {
			hasEq = true
			isRegex = strings.TrimSpace(cur.String()) == "regex"
			cur.WriteByte(ch)
			continue
		}
		switch ch {
		case '[':
			if isRegex {
				inBracket = true
				bracketPos = 0
			}
			cur.WriteByte(ch)
		case '{':
			if isRegex {
				braceDepth++
			}
			cur.WriteByte(ch)
		case '}':
			if isRegex && braceDepth > 0 {
				braceDepth--
			}
			cur.WriteByte(ch)
		case '(':
			if isRegex {
				parenDepth++
			}
			cur.WriteByte(ch)
		case ')':
			if isRegex && parenDepth > 0 {
				parenDepth--
			}
			cur.WriteByte(ch)
		case ',':
			if braceDepth == 0 && parenDepth == 0 {
				parts = append(parts, cur.String())
				cur.Reset()
				hasEq = false
				isRegex = false
				continue
			}
			cur.WriteByte(ch)
		default:
			cur.WriteByte(ch)
		}
	}
	if escaped {
		cur.WriteByte('\\')
	}
	parts = append(parts, cur.String())
	return parts, nil
}
