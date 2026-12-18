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
