package explore

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	sarifSchemaURI = "https://json.schemastore.org/sarif-2.1.0.json"
	sarifVersion   = "2.1.0"
	sarifInfoURI   = "https://github.com/ironpark/homun"
)

var reFileLine = regexp.MustCompile(`@?([A-Za-z0-9_./-]+\.go):([0-9]+)`)

type sarifLog struct {
	Schema  string     `json:"$schema"`
	Version string     `json:"version"`
	Runs    []sarifRun `json:"runs"`
}

type sarifRun struct {
	Tool    sarifTool     `json:"tool"`
	Results []sarifResult `json:"results"`
}

type sarifTool struct {
	Driver sarifDriver `json:"driver"`
}

type sarifDriver struct {
	Name           string      `json:"name"`
	InformationURI string      `json:"informationUri"`
	Version        string      `json:"version,omitempty"`
	Rules          []sarifRule `json:"rules"`
}

type sarifRule struct {
	ID               string       `json:"id"`
	Name             string       `json:"name"`
	ShortDescription sarifMessage `json:"shortDescription"`
	DefaultConfig    sarifLevel   `json:"defaultConfiguration"`
}

type sarifLevel struct {
	Level string `json:"level"`
}

type sarifMessage struct {
	Text string `json:"text"`
}

type sarifResult struct {
	RuleID              string                 `json:"ruleId"`
	Level               string                 `json:"level"`
	Message             sarifMessage           `json:"message"`
	PartialFingerprints map[string]string      `json:"partialFingerprints,omitempty"`
	Locations           []sarifLocation        `json:"locations,omitempty"`
	Properties          map[string]interface{} `json:"properties,omitempty"`
}

type sarifLocation struct {
	PhysicalLocation *sarifPhysicalLocation `json:"physicalLocation,omitempty"`
	LogicalLocations []sarifLogicalLocation `json:"logicalLocations,omitempty"`
}

type sarifPhysicalLocation struct {
	ArtifactLocation sarifArtifactLocation `json:"artifactLocation"`
	Region           *sarifRegion          `json:"region,omitempty"`
}

type sarifArtifactLocation struct {
	URI string `json:"uri"`
}

type sarifRegion struct {
	StartLine int `json:"startLine"`
}

type sarifLogicalLocation struct {
	Name               string `json:"name"`
	FullyQualifiedName string `json:"fullyQualifiedName,omitempty"`
	Kind               string `json:"kind,omitempty"`
}

func sarifRuleID(kind string) string {
	var b strings.Builder
	b.WriteString("homun/")
	k := strings.ToLower(strings.TrimSpace(kind))
	if k == "" {
		k = "failure"
	}
	for _, r := range k {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func sarifRuleDescription(kind string) string {
	switch kind {
	case "failure":
		return "Property-based test counterexample"
	case "corpus_failure":
		return "Known regression corpus failure"
	case "corpus_strict_failure":
		return "Strict regression corpus validation failure"
	case "coverage_failure":
		return "Coverage threshold or assertion failure"
	case "gave_up":
		return "Property discarded too many inputs"
	case "race":
		return "Data race detected"
	case "crash":
		return "Test binary crash or panic"
	case "timeout":
		return "Test binary timeout"
	case "goexit":
		return "Unexpected runtime.Goexit inside property"
	case "launch_error":
		return "Test binary launch failure"
	case "test_failure":
		return "Go test failure"
	default:
		return "homun explore finding: " + kind
	}
}

func sarifLevelForFinding(f *Finding) string {
	if f.Flaky || f.Kind == "coverage_failure" || f.Kind == "gave_up" {
		return "warning"
	}
	return "error"
}

func resolveSARIFLocation(f *Finding, modRoot string, pkgInfoByPath map[string]pkgInfo) (uri string, startLine int) {
	startLine = 1
	pInfo, hasPkg := pkgInfoByPath[f.Package]

	toRelURI := func(absPath string) string {
		if modRoot != "" {
			if rel, err := filepath.Rel(modRoot, absPath); err == nil && rel != "" && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != ".." {
				return filepath.ToSlash(rel)
			}
		}
		return filepath.ToSlash(absPath)
	}

	// Best-effort extraction from FailureSig first, then Summary.
	for _, src := range []string{f.FailureSig, f.Summary} {
		if m := reFileLine.FindStringSubmatch(src); len(m) == 3 {
			candFile := m[1]
			line, err := strconv.Atoi(m[2])
			if err != nil || line <= 0 {
				line = 1
			}
			if hasPkg && pInfo.Dir != "" {
				if filepath.IsAbs(candFile) {
					return toRelURI(candFile), line
				}
				return toRelURI(filepath.Join(pInfo.Dir, candFile)), line
			}
			return filepath.ToSlash(candFile), line
		}
	}

	if hasPkg && pInfo.Dir != "" {
		if len(pInfo.TestGoFiles) > 0 {
			return toRelURI(filepath.Join(pInfo.Dir, pInfo.TestGoFiles[0])), 1
		}
		if len(pInfo.XTestGoFiles) > 0 {
			return toRelURI(filepath.Join(pInfo.Dir, pInfo.XTestGoFiles[0])), 1
		}
		return toRelURI(pInfo.Dir), 1
	}
	if modRoot != "" {
		return "go.mod", 1
	}
	if f.Package != "" {
		return filepath.ToSlash(f.Package), 1
	}
	return "go.mod", 1
}

// RenderSARIF renders rep as a SARIF 2.1.0 JSON document suitable for GitHub Code Scanning.
func RenderSARIF(rep *Report, opts Options, modRoot string, pkgInfoByPath map[string]pkgInfo) ([]byte, error) {
	rulesMap := make(map[string]sarifRule)
	results := make([]sarifResult, 0, len(rep.Findings))

	for _, f := range rep.Findings {
		ruleID := sarifRuleID(f.Kind)
		lvl := sarifLevelForFinding(f)
		if _, exists := rulesMap[ruleID]; !exists {
			rulesMap[ruleID] = sarifRule{
				ID:               ruleID,
				Name:             f.Kind,
				ShortDescription: sarifMessage{Text: sarifRuleDescription(f.Kind)},
				DefaultConfig:    sarifLevel{Level: lvl},
			}
		}

		msgParts := []string{}
		if f.Summary != "" {
			msgParts = append(msgParts, stripANSI(f.Summary))
		} else {
			msgParts = append(msgParts, fmt.Sprintf("%s (%s)", stripANSI(f.PropID), stripANSI(f.FailureSig)))
		}
		if f.ReproduceCmd != "" {
			msgParts = append(msgParts, "Reproduce: "+stripANSI(f.ReproduceCmd))
		}

		uri, line := resolveSARIFLocation(f, modRoot, pkgInfoByPath)
		fqName := f.PropID
		if f.Package != "" {
			fqName = f.Package + "." + f.PropID
		}

		props := map[string]interface{}{
			"package":     f.Package,
			"propId":      f.PropID,
			"testName":    f.TestName,
			"failureSig":  f.FailureSig,
			"known":       f.Known,
			"verified":    f.Verified,
			"flaky":       f.Flaky,
			"alsoFound":   f.AlsoFound,
			"occurrences": f.Occurrences,
			"bestSeed":    f.BestSeed,
			"bestSeedHex": f.BestSeedHex,
		}
		if f.BaselineStatus != "" {
			props["baselineStatus"] = f.BaselineStatus
		}
		if f.ReproduceCmd != "" {
			props["reproduceCmd"] = f.ReproduceCmd
		}
		if f.ValidToken && f.ReplayToken != "" && len(f.ReplayToken) <= maxInlineReplayChars {
			props["replayToken"] = f.ReplayToken
		}

		results = append(results, sarifResult{
			RuleID:  ruleID,
			Level:   lvl,
			Message: sarifMessage{Text: strings.Join(msgParts, "\n")},
			PartialFingerprints: map[string]string{
				"homunFindingId/v1": f.ID,
			},
			Locations: []sarifLocation{
				{
					PhysicalLocation: &sarifPhysicalLocation{
						ArtifactLocation: sarifArtifactLocation{URI: uri},
						Region:           &sarifRegion{StartLine: line},
					},
					LogicalLocations: []sarifLogicalLocation{
						{
							Name:               f.PropID,
							FullyQualifiedName: fqName,
							Kind:               "function",
						},
					},
				},
			},
			Properties: props,
		})
	}

	ruleKeys := make([]string, 0, len(rulesMap))
	for k := range rulesMap {
		ruleKeys = append(ruleKeys, k)
	}
	slices.Sort(ruleKeys)
	rules := make([]sarifRule, 0, len(ruleKeys))
	for _, k := range ruleKeys {
		rules = append(rules, rulesMap[k])
	}

	version := strings.TrimSpace(opts.Version)
	if version == "" {
		version = "dev"
	}
	log := sarifLog{
		Schema:  sarifSchemaURI,
		Version: sarifVersion,
		Runs: []sarifRun{
			{
				Tool: sarifTool{
					Driver: sarifDriver{
						Name:           "homun explore",
						InformationURI: sarifInfoURI,
						Version:        version,
						Rules:          rules,
					},
				},
				Results: results,
			},
		},
	}
	data, err := json.MarshalIndent(log, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal SARIF: %w", err)
	}
	return append(data, '\n'), nil
}

// WriteSARIF atomically writes SARIF JSON bytes to path (refusing symlinks and non-regular targets).
func WriteSARIF(path string, data []byte) error {
	if err := writeAtomicBytes(path, data, 0o644); err != nil {
		return fmt.Errorf("write SARIF %s: %w", path, err)
	}
	return nil
}
