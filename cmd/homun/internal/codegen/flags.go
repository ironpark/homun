package codegen

import (
	"errors"
	"fmt"
	"go/build/constraint"
	"go/token"
	"slices"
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

func (g *generator) parseMethodFlags(stateful []string, seenStateful map[string]bool, skipList, customList []string) error {
	if len(stateful) == 0 && (len(skipList) > 0 || len(customList) > 0) {
		return errors.New("homun gen: -skip-methods and -custom-args require at least one -stateful target")
	}
	parseOne := func(flagName, raw string) (string, string, error) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return "", "", fmt.Errorf("homun gen: empty entry in %s", flagName)
		}
		parts := strings.Split(raw, ".")
		switch len(parts) {
		case 1:
			if len(stateful) != 1 {
				return "", "", fmt.Errorf("homun gen: %s entry %q must be qualified as Iface.Method when multiple -stateful interfaces are specified", flagName, raw)
			}
			return stateful[0], parts[0], nil
		case 2:
			iface, method := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
			if iface == "" || method == "" {
				return "", "", fmt.Errorf("homun gen: invalid %s entry %q (expected Iface.Method)", flagName, raw)
			}
			if !seenStateful[iface] {
				return "", "", fmt.Errorf("homun gen: %s references unknown -stateful interface %q", flagName, iface)
			}
			return iface, method, nil
		default:
			return "", "", fmt.Errorf("homun gen: invalid %s entry %q (expected Method or Iface.Method)", flagName, raw)
		}
	}

	for _, raw := range skipList {
		iface, method, err := parseOne("-skip-methods", raw)
		if err != nil {
			return err
		}
		if g.skipMethods[iface] == nil {
			g.skipMethods[iface] = make(map[string]bool)
		}
		if g.skipMethods[iface][method] {
			return fmt.Errorf("homun gen: duplicate -skip-methods entry %s.%s", iface, method)
		}
		g.skipMethods[iface][method] = true
	}
	for _, raw := range customList {
		iface, method, err := parseOne("-custom-args", raw)
		if err != nil {
			return err
		}
		if g.customArgs[iface] == nil {
			g.customArgs[iface] = make(map[string]bool)
		}
		if g.customArgs[iface][method] {
			return fmt.Errorf("homun gen: duplicate -custom-args entry %s.%s", iface, method)
		}
		if g.skipMethods[iface][method] {
			return fmt.Errorf("homun gen: %s.%s cannot appear in both -skip-methods and -custom-args", iface, method)
		}
		g.customArgs[iface][method] = true
	}
	return nil
}

func (g *generator) parseBundleFlags(stateful []string, seenStateful map[string]bool, rawBundles []string) error {
	if len(rawBundles) == 0 {
		return nil
	}
	if len(stateful) == 0 {
		return errors.New("homun gen: -bundle requires at least one -stateful target")
	}

	var entries []string
	for _, raw := range rawBundles {
		if strings.TrimSpace(raw) == "" {
			return errors.New("homun gen: empty -bundle specification")
		}
		for part := range strings.SplitSeq(raw, ";") {
			part = strings.TrimSpace(part)
			if part == "" {
				return fmt.Errorf("homun gen: empty -bundle entry in %q", raw)
			}
			entries = append(entries, part)
		}
	}

	type bundleParamKey struct {
		iface  string
		method string
		param  string
	}
	seenPoolByIface := make(map[string]map[string]string)
	seenParam := make(map[bundleParamKey]string)

	for _, entry := range entries {
		poolRaw, selListRaw, hasColon := strings.Cut(entry, ":")
		if !hasColon {
			return fmt.Errorf("homun gen: invalid -bundle %q (expected Pool:Method.param,...)", entry)
		}
		poolName := strings.TrimSpace(poolRaw)
		if !token.IsIdentifier(poolName) || poolName == "_" {
			return fmt.Errorf("homun gen: invalid -bundle pool name %q (must be a valid Go identifier)", poolName)
		}
		exportedPool := exportIdent(poolName)
		selListRaw = strings.TrimSpace(selListRaw)
		if selListRaw == "" {
			return fmt.Errorf("homun gen: -bundle pool %q has empty selector list", poolName)
		}

		var poolIface string
		var selectors []bundleSelectorSpec
		for rawSel := range strings.SplitSeq(selListRaw, ",") {
			selStr := strings.TrimSpace(rawSel)
			if selStr == "" {
				return fmt.Errorf("homun gen: -bundle pool %q contains an empty selector in %q", poolName, entry)
			}
			parts := strings.Split(selStr, ".")
			var iface, method, param string
			switch len(parts) {
			case 2:
				if len(stateful) != 1 {
					return fmt.Errorf("homun gen: -bundle selector %q must be qualified as Iface.Method.param when multiple -stateful interfaces are specified", selStr)
				}
				iface = stateful[0]
				method = strings.TrimSpace(parts[0])
				param = strings.TrimSpace(parts[1])
			case 3:
				iface = strings.TrimSpace(parts[0])
				method = strings.TrimSpace(parts[1])
				param = strings.TrimSpace(parts[2])
				if !seenStateful[iface] {
					return fmt.Errorf("homun gen: -bundle references unknown -stateful interface %q in %q", iface, selStr)
				}
			default:
				return fmt.Errorf("homun gen: invalid -bundle selector %q (expected Method.param or Iface.Method.param)", selStr)
			}
			param, mixed := strings.CutSuffix(param, "?")
			param = strings.TrimSpace(param)
			if iface == "" || method == "" || param == "" || strings.Contains(param, "?") {
				return fmt.Errorf("homun gen: invalid -bundle selector %q (expected Method.param[?] or Iface.Method.param[?])", selStr)
			}
			if param == "_" {
				return fmt.Errorf("homun gen: -bundle selector %q cannot bind blank parameter \"_\"; use positional names arg0, arg1, ... for unnamed parameters", selStr)
			}
			if poolIface == "" {
				poolIface = iface
			} else if poolIface != iface {
				return fmt.Errorf("homun gen: -bundle pool %q cannot mix selectors from multiple interfaces (%s and %s)", poolName, poolIface, iface)
			}
			if g.skipMethods[iface][method] {
				return fmt.Errorf("homun gen: -bundle cannot bind skipped method %s.%s", iface, method)
			}
			if g.customArgs[iface][method] {
				return fmt.Errorf("homun gen: -bundle cannot be combined with -custom-args on %s.%s", iface, method)
			}
			key := bundleParamKey{iface: iface, method: method, param: param}
			if prevPool, dup := seenParam[key]; dup {
				return fmt.Errorf("homun gen: -bundle duplicate binding for %s.%s.%s (already bound to pool %q)", iface, method, param, prevPool)
			}
			seenParam[key] = poolName
			selectors = append(selectors, bundleSelectorSpec{iface: iface, method: method, param: param, mixed: mixed})
		}

		if seenPoolByIface[poolIface] == nil {
			seenPoolByIface[poolIface] = make(map[string]string)
		}
		if prevRaw, dup := seenPoolByIface[poolIface][exportedPool]; dup {
			return fmt.Errorf("homun gen: duplicate -bundle pool %q on interface %s (collides with %q as Bundle%s)", poolName, poolIface, prevRaw, exportedPool)
		}
		seenPoolByIface[poolIface][exportedPool] = poolName
		g.bundles[poolIface] = append(g.bundles[poolIface], bundlePoolSpec{
			rawName:      poolName,
			exportedName: exportedPool,
			iface:        poolIface,
			selectors:    selectors,
		})
	}
	return nil
}

func (g *generator) auditFlagHeader() string {
	var parts []string
	var skips []string
	for iface, ms := range g.skipMethods {
		for m := range ms {
			skips = append(skips, iface+"."+m)
		}
	}
	slices.Sort(skips)
	if len(skips) > 0 {
		parts = append(parts, "-skip-methods="+strings.Join(skips, ","))
	}
	var customs []string
	for iface, ms := range g.customArgs {
		for m := range ms {
			customs = append(customs, iface+"."+m)
		}
	}
	slices.Sort(customs)
	if len(customs) > 0 {
		parts = append(parts, "-custom-args="+strings.Join(customs, ","))
	}
	var bundleIfaces []string
	for iface := range g.bundles {
		bundleIfaces = append(bundleIfaces, iface)
	}
	slices.Sort(bundleIfaces)
	for _, iface := range bundleIfaces {
		for _, pool := range g.bundles[iface] {
			var sels []string
			for _, sel := range pool.selectors {
				s := sel.iface + "." + sel.method + "." + sel.param
				if sel.mixed {
					s += "?"
				}
				sels = append(sels, s)
			}
			parts = append(parts, "-bundle="+pool.rawName+":"+strings.Join(sels, ","))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "// Options: " + strings.Join(parts, " ")
}
