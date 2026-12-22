package homun

import (
	"fmt"
	"math"
	"slices"
	"strings"
)

// wilsonUpperBound computes the one-sided 99.95% Wilson score upper confidence bound (z ≈ 3.2905)
// for hits successes out of n trials, returning a value in [0, 1].
func wilsonUpperBound(hits, n int) float64 {
	if n <= 0 {
		return 1.0
	}
	if hits >= n {
		return 1.0
	}
	const z = 3.2905267314919255 // Phi^-1(0.9995): <0.05% false-positive rate per requirement
	nf := float64(n)
	p := float64(hits) / nf
	z2 := z * z
	denom := 1.0 + z2/nf
	center := p + z2/(2.0*nf)
	margin := z * math.Sqrt((p*(1.0-p)+z2/(4.0*nf))/nf)
	ub := (center + margin) / denom
	if ub > 1.0 {
		return 1.0
	}
	return ub
}

func formatDistributionReport(header string, total int, labelHits map[string]int, coverReqs map[string]float64, coverHits map[string]int) (report string, failed bool) {
	coverNames := make([]string, 0, len(coverReqs))
	for k := range coverReqs {
		coverNames = append(coverNames, k)
	}
	slices.Sort(coverNames)

	labelNames := make([]string, 0, len(labelHits))
	for k := range labelHits {
		labelNames = append(labelNames, k)
	}
	slices.Sort(labelNames)

	var sb strings.Builder
	fmt.Fprintf(&sb, "%s (%d passing checks):\n", header, total)
	for _, name := range coverNames {
		minPct := coverReqs[name]
		hits := coverHits[name]
		pct := 0.0
		if total > 0 {
			pct = float64(hits) * 100.0 / float64(total)
		}
		ubPct := wilsonUpperBound(hits, total) * 100.0
		status := "PASS"
		switch {
		case pct >= minPct:
			status = "PASS"
		case ubPct < minPct:
			status = "FAIL"
			failed = true
		default:
			status = "WARN"
		}
		fmt.Fprintf(&sb, "  [%s] %-24s %5d/%-5d (%6.2f%%, required >= %.2f%%, 99.95%% UB %.2f%%)\n",
			status, name, hits, total, pct, minPct, ubPct)
	}
	for _, name := range labelNames {
		hits := labelHits[name]
		pct := 0.0
		if total > 0 {
			pct = float64(hits) * 100.0 / float64(total)
		}
		fmt.Fprintf(&sb, "  [INFO] %-24s %5d/%-5d (%6.2f%%)\n", name, hits, total, pct)
	}
	return strings.TrimRight(sb.String(), "\n"), failed
}

func formatAssertionsReport(header string, total int, alwaysCounts, sometimesCounts map[string]int, expectReached []string) (report string, failed bool) {
	alwaysNames := make([]string, 0, len(alwaysCounts))
	for k := range alwaysCounts {
		alwaysNames = append(alwaysNames, k)
	}
	slices.Sort(alwaysNames)

	sometimesNames := make([]string, 0, len(sometimesCounts))
	for k := range sometimesCounts {
		sometimesNames = append(sometimesNames, k)
	}
	slices.Sort(sometimesNames)

	var unreached []string
	if len(expectReached) > 0 {
		seen := make(map[string]struct{}, len(expectReached))
		for _, name := range expectReached {
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			if alwaysCounts[name] == 0 {
				if _, observedSometimes := sometimesCounts[name]; !observedSometimes {
					unreached = append(unreached, name)
				}
			}
		}
		slices.Sort(unreached)
	}

	if len(alwaysNames) == 0 && len(sometimesNames) == 0 && len(unreached) == 0 {
		return "", false
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "%s (%d passing checks):\n", header, total)
	for _, name := range alwaysNames {
		hits := alwaysCounts[name]
		pct := 0.0
		if total > 0 {
			pct = float64(hits) * 100.0 / float64(total)
		}
		fmt.Fprintf(&sb, "  [ALWAYS]    %-24s %5d/%-5d (%6.2f%%)\n", name, hits, total, pct)
	}
	for _, name := range sometimesNames {
		hits := sometimesCounts[name]
		pct := 0.0
		if total > 0 {
			pct = float64(hits) * 100.0 / float64(total)
		}
		status := "PASS"
		if hits == 0 {
			status = "FAIL"
			failed = true
		}
		fmt.Fprintf(&sb, "  [SOMETIMES] %-24s %5d/%-5d (%6.2f%%, %s)\n", name, hits, total, pct, status)
	}
	for _, name := range unreached {
		failed = true
		fmt.Fprintf(&sb, "  [EXPECT]    %-24s %5d/%-5d (%6.2f%%, FAIL - never reached)\n", name, 0, total, 0.0)
	}
	return strings.TrimRight(sb.String(), "\n"), failed
}

func formatVacuousWarningsReport(header string, warnings []string) string {
	if len(warnings) == 0 {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s:\n", header)
	for _, w := range warnings {
		fmt.Fprintf(&sb, "  [WARN] %s\n", w)
	}
	return strings.TrimRight(sb.String(), "\n")
}

func formatStatefulDiagnostics(passed int, machines []statefulMachineStats) string {
	if len(machines) == 0 || passed <= 0 {
		return ""
	}
	var sb strings.Builder
	for mIdx, m := range machines {
		var neverExec []string
		var activeIdxs []int
		for i, name := range m.actions {
			if m.execCounts[i] == 0 {
				neverExec = append(neverExec, name)
			} else {
				activeIdxs = append(activeIdxs, i)
			}
		}

		hasTransitionInfo := m.hasTransitions && len(activeIdxs) >= 1
		if len(neverExec) == 0 && !hasTransitionInfo {
			continue
		}

		if sb.Len() > 0 {
			sb.WriteByte('\n')
		}
		if len(machines) == 1 {
			fmt.Fprintf(&sb, "homun: stateful diagnostics (%d passing checks):\n", passed)
		} else {
			fmt.Fprintf(&sb, "homun: stateful diagnostics #%d (%d passing checks):\n", mIdx+1, passed)
		}

		if len(neverExec) > 0 {
			fmt.Fprintf(&sb, "  [WARN] never-executed actions (%d/%d): %s (check Pre() or Weights)\n",
				len(neverExec), len(m.actions), strings.Join(neverExec, ", "))
		}

		if hasTransitionInfo {
			totalPairs := len(activeIdxs) * len(activeIdxs)
			observedPairs := 0
			var missingSample []string
			const maxMissingSample = 8
			for _, a := range activeIdxs {
				for _, b := range activeIdxs {
					key := (uint64(uint32(a)) << 32) | uint64(uint32(b))
					if m.transitions[key] > 0 {
						observedPairs++
					} else if len(activeIdxs) <= 32 && len(missingSample) < maxMissingSample {
						missingSample = append(missingSample, m.actions[a]+"->"+m.actions[b])
					}
				}
			}
			pct := float64(observedPairs) * 100.0 / float64(totalPairs)
			fmt.Fprintf(&sb, "  [INFO] action transitions observed (active actions): %d/%d pairs (%.1f%%)\n",
				observedPairs, totalPairs, pct)
			if len(missingSample) > 0 {
				suffix := ""
				missingTotal := totalPairs - observedPairs
				if missingTotal > len(missingSample) {
					suffix = fmt.Sprintf(" (+%d more)", missingTotal-len(missingSample))
				}
				fmt.Fprintf(&sb, "  [INFO] uncovered transition sample: %s%s\n", strings.Join(missingSample, ", "), suffix)
			}
		}
	}
	return strings.TrimRight(sb.String(), "\n")
}
