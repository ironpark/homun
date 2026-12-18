package codegen

import (
	"errors"
	"fmt"
	"go/build/constraint"
	"strings"
	"unicode"
)

func parseBuildTags(raw string) (tags []string, expr string, err error) {
	if raw == "" {
		return nil, "", nil
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, "", errors.New("homun gen: -tags must not be empty whitespace")
	}
	seen := make(map[string]bool)
	for _, commaSeg := range strings.Split(trimmed, ",") {
		fields := strings.Fields(commaSeg)
		if len(fields) == 0 {
			return nil, "", fmt.Errorf("homun gen: invalid -tags %q (empty tag entry)", raw)
		}
		for _, t := range fields {
			for _, r := range t {
				if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '.' {
					return nil, "", fmt.Errorf("homun gen: invalid build tag %q (allowed characters: Unicode letters, digits, '_', '.')", t)
				}
			}
			if !seen[t] {
				seen[t] = true
				tags = append(tags, t)
			}
		}
	}
	expr = strings.Join(tags, " && ")
	if _, err := constraint.Parse("//go:build " + expr); err != nil {
		return nil, "", fmt.Errorf("homun gen: invalid build constraint %q: %w", expr, err)
	}
	return tags, expr, nil
}

type bundleSelectorSpec struct {
	iface  string
	method string
	param  string
	mixed  bool
}

type bundlePoolSpec struct {
	rawName      string
	exportedName string
	iface        string
	selectors    []bundleSelectorSpec
}
