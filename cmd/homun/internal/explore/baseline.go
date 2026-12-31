package explore

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
)

const maxBaselineFileBytes = 32 * 1024 * 1024 // 32 MiB

func loadBaselineReport(path string) (*Report, map[findingKey]*Finding, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("homun explore: baseline %s: %w", path, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("homun explore: baseline %s must be a regular non-symlink file", path)
	}
	data, err := readBoundedFile(path, maxBaselineFileBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("homun explore: read baseline %s: %w", path, err)
	}
	var rep Report
	if err := json.Unmarshal(data, &rep); err != nil {
		return nil, nil, fmt.Errorf("homun explore: parse baseline %s: %w", path, err)
	}
	if rep.Schema != "homun.explore.v1" {
		return nil, nil, fmt.Errorf("homun explore: baseline %s has unsupported schema %q (expected homun.explore.v1)", path, rep.Schema)
	}
	byKey := make(map[findingKey]*Finding, len(rep.Findings))
	for _, f := range rep.Findings {
		if f == nil {
			continue
		}
		k := findingKey{pkg: f.Package, propID: f.PropID, sig: f.FailureSig}
		byKey[k] = f
	}
	return &rep, byKey, nil
}

func applyBaselineDiff(path string, baseRep *Report, baseByKey map[findingKey]*Finding, findings []*Finding) *BaselineSummary {
	if baseRep == nil {
		return nil
	}
	seenCurrent := make(map[findingKey]bool, len(findings))
	var newCount, existingCount int
	for _, f := range findings {
		k := findingKey{pkg: f.Package, propID: f.PropID, sig: f.FailureSig}
		seenCurrent[k] = true
		if _, ok := baseByKey[k]; ok {
			f.BaselineStatus = "existing"
			existingCount++
		} else {
			f.BaselineStatus = "new"
			newCount++
		}
	}

	var resolved []BaselineFindingRef
	for k, bf := range baseByKey {
		if seenCurrent[k] {
			continue
		}
		resolved = append(resolved, BaselineFindingRef{
			ID:         bf.ID,
			Kind:       bf.Kind,
			Package:    bf.Package,
			PropID:     bf.PropID,
			TestName:   bf.TestName,
			FailureSig: bf.FailureSig,
			Summary:    bf.Summary,
		})
	}
	slices.SortFunc(resolved, func(a, b BaselineFindingRef) int {
		if c := strings.Compare(a.Package, b.Package); c != 0 {
			return c
		}
		if c := strings.Compare(a.PropID, b.PropID); c != 0 {
			return c
		}
		return strings.Compare(a.FailureSig, b.FailureSig)
	})

	return &BaselineSummary{
		Path:             path,
		TotalFindings:    len(baseByKey),
		NewFindings:      newCount,
		ExistingFindings: existingCount,
		ResolvedFindings: len(resolved),
		Resolved:         resolved,
	}
}
