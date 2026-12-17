package linearize

import (
	"fmt"
	"html"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// FormatHTMLTimeline renders a self-contained, zero-external-dependency HTML swimlane
// timeline of concurrent operations.
//
// When checked is false (for example, a worker panicked or deadlocked before linearize.Check
// ran), the verdict badge is rendered as "Not Checked" rather than mislabeling a zero-value
// Result as "Linearizable".
func FormatHTMLTimeline[M any](title string, prefixLogs []string, ops []Op[M], checked bool, res Result[M]) string {
	if title == "" {
		title = "homun parallel timeline"
	}

	badgeText := "Not Checked"
	badgeClass := "badge-unchecked"
	if checked {
		switch res.Verdict {
		case Linearizable:
			badgeText = "Linearizable"
			badgeClass = "badge-ok"
		case NonLinearizable:
			badgeText = "Non-Linearizable"
			badgeClass = "badge-fail"
		case Unknown:
			badgeText = "Unknown"
			badgeClass = "badge-warn"
		default:
			badgeText = res.Verdict.String()
			badgeClass = "badge-warn"
		}
	}

	// Build 1-based linearization witness index map (Order when Linearizable,
	// BestPrefix + Blocked when NonLinearizable).
	orderPos := make(map[int]int)
	prefixPos := make(map[int]int)
	blockedErr := make(map[int]string)
	if checked && res.Verdict == Linearizable {
		for stepIdx, opIdx := range res.Order {
			orderPos[opIdx] = stepIdx + 1
		}
	} else if checked && res.Verdict == NonLinearizable {
		for stepIdx, opIdx := range res.BestPrefix {
			prefixPos[opIdx] = stepIdx + 1
		}
		for _, bo := range res.Blocked {
			blockedErr[bo.OpIdx] = bo.Err
		}
	}

	completedCount := 0
	incompleteCount := 0
	var minSeq, maxSeq int64
	workerSet := make(map[int]struct{})
	for i, op := range ops {
		if op.Incomplete {
			incompleteCount++
		} else {
			completedCount++
		}
		if i == 0 || op.CallSeq < minSeq {
			minSeq = op.CallSeq
		}
		end := op.ReturnSeq
		if op.Incomplete || end < op.CallSeq {
			end = op.CallSeq
		}
		if i == 0 || end > maxSeq {
			maxSeq = end
		}
		workerSet[op.Worker] = struct{}{}
	}
	if incompleteCount > 0 {
		maxSeq++ // Leave visual headroom on the right for open-ended incomplete bars.
	}
	span := maxSeq - minSeq
	if span <= 0 {
		span = 1
	}

	workers := make([]int, 0, len(workerSet))
	for w := range workerSet {
		workers = append(workers, w)
	}
	slices.Sort(workers)

	var b strings.Builder
	b.WriteString("<!DOCTYPE html>\n<html lang=\"en\">\n<head>\n<meta charset=\"utf-8\">\n")
	fmt.Fprintf(&b, "<title>%s</title>\n", html.EscapeString(title))
	b.WriteString(`<style>
:root{--bg:#0f172a;--panel:#1e293b;--border:#334155;--text:#e2e8f0;--muted:#94a3b8;--ok:#16a34a;--fail:#dc2626;--warn:#d97706;--bar:#2563eb;--indet-ok:#0d9488;--indet-omit:#64748b}
*{box-sizing:border-box}
body{margin:0;padding:24px;background:var(--bg);color:var(--text);font:14px/1.5 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif}
.wrap{max-width:1200px;margin:0 auto}
header{display:flex;flex-wrap:wrap;align-items:center;gap:12px;margin-bottom:16px}
h1{margin:0;font-size:20px;font-weight:600}
.badge{padding:3px 10px;border-radius:999px;font-size:12px;font-weight:600;letter-spacing:.02em}
.badge-ok{background:rgba(22,163,74,.2);color:#86efac;border:1px solid var(--ok)}
.badge-fail{background:rgba(220,38,38,.2);color:#fca5a5;border:1px solid var(--fail)}
.badge-warn{background:rgba(217,119,6,.2);color:#fde68a;border:1px solid var(--warn)}
.badge-unchecked{background:rgba(148,163,184,.18);color:#cbd5e1;border:1px solid var(--border)}
.card{background:var(--panel);border:1px solid var(--border);border-radius:10px;padding:16px;margin-bottom:16px}
.meta{display:flex;flex-wrap:wrap;gap:18px;color:var(--muted);font-size:13px}
.meta strong{color:var(--text)}
.reason{margin-top:10px;padding:10px 12px;background:#0b1220;border-left:3px solid var(--fail);border-radius:4px;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:12px;white-space:pre-wrap;word-break:break-word}
.prefix{margin:8px 0 0;padding:10px 12px;background:#0b1220;border-radius:6px;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:12px;white-space:pre-wrap}
.legend{display:flex;flex-wrap:wrap;gap:14px;font-size:12px;color:var(--muted);margin-bottom:12px}
.legend span{display:inline-flex;align-items:center;gap:6px}
.swatch{width:14px;height:10px;border-radius:3px;display:inline-block}
.lane{display:grid;grid-template-columns:64px 1fr;gap:10px;align-items:start;padding:8px 0;border-top:1px solid var(--border)}
.lane:first-of-type{border-top:none}
.lane-label{font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-weight:600;color:var(--muted);padding-top:4px}
.tracks{display:flex;flex-direction:column;gap:6px}
.track{position:relative;height:28px;background:#0b1220;border-radius:5px;overflow:hidden}
.op{position:absolute;top:2px;height:24px;min-width:10px;padding:0 6px;border-radius:4px;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:11px;line-height:24px;white-space:nowrap;overflow:hidden;text-overflow:ellipsis;color:#fff}
.op-complete{background:var(--bar);border:1px solid #60a5fa}
.op-prefix-ok{background:#15803d;border:1px solid #4ade80}
.op-blocked{background:#b91c1c;border:2px solid #fca5a5}
.op-indet-exec{background:var(--indet-ok);border:1px dashed #5eead4}
.op-indet-omit{background:var(--indet-omit);border:1px dashed #cbd5e1;opacity:.85}
.witness{display:inline-block;margin-right:4px;padding:0 4px;border-radius:3px;background:rgba(15,23,42,.55);font-weight:700}
.diag-box{margin-top:12px;padding:10px 12px;background:#0b1220;border-left:3px solid var(--warn);border-radius:4px;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:12px;white-space:pre-wrap;word-break:break-word}
table{width:100%;border-collapse:collapse;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:12px}
th,td{text-align:left;padding:6px 8px;border-top:1px solid var(--border)}
th{color:var(--muted);border-top:none}
</style>
</head>
<body>
<div class="wrap">
<header>
`)
	fmt.Fprintf(&b, "<h1>%s</h1>\n", html.EscapeString(title))
	fmt.Fprintf(&b, "<span class=\"badge %s\">%s</span>\n", badgeClass, html.EscapeString(badgeText))
	b.WriteString("</header>\n")

	// Summary card.
	b.WriteString("<section class=\"card\">\n<div class=\"meta\">\n")
	fmt.Fprintf(&b, "<span>Operations: <strong>%d</strong> (%d completed, %d incomplete)</span>\n", len(ops), completedCount, incompleteCount)
	fmt.Fprintf(&b, "<span>Workers: <strong>%d</strong></span>\n", len(workers))
	if checked {
		fmt.Fprintf(&b, "<span>Search Nodes: <strong>%d</strong></span>\n", res.Nodes)
	}
	b.WriteString("</div>\n")
	if checked && res.Reason != "" {
		fmt.Fprintf(&b, "<div class=\"reason\">%s</div>\n", html.EscapeString(res.Reason))
	}
	if checked && res.Verdict == NonLinearizable && (len(res.BestPrefix) > 0 || len(res.Blocked) > 0) {
		completedInPrefix := 0
		for _, opIdx := range res.BestPrefix {
			if opIdx >= 0 && opIdx < len(ops) && !ops[opIdx].Incomplete {
				completedInPrefix++
			}
		}
		var diag strings.Builder
		fmt.Fprintf(&diag, "Longest Valid Prefix (%d/%d completed ops):", completedInPrefix, completedCount)
		if len(res.BestPrefix) == 0 {
			diag.WriteString("\n  (none)")
		} else {
			for i, opIdx := range res.BestPrefix {
				if opIdx >= 0 && opIdx < len(ops) {
					fmt.Fprintf(&diag, "\n  #%d W%d %s", i+1, ops[opIdx].Worker, ops[opIdx].Desc)
				}
			}
		}
		if len(res.Blocked) > 0 {
			diag.WriteString("\nBlocked Next Ops:")
			for _, bo := range res.Blocked {
				if bo.OpIdx >= 0 && bo.OpIdx < len(ops) {
					fmt.Fprintf(&diag, "\n  W%d %s -> %s", ops[bo.OpIdx].Worker, ops[bo.OpIdx].Desc, bo.Err)
				}
			}
		}
		fmt.Fprintf(&b, "<div class=\"diag-box\">%s</div>\n", html.EscapeString(diag.String()))
	}
	if len(prefixLogs) > 0 {
		b.WriteString("<div style=\"margin-top:12px;color:var(--muted);font-size:12px\">Sequential Prefix:</div>\n")
		b.WriteString("<pre class=\"prefix\">")
		for i, line := range prefixLogs {
			if i > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(html.EscapeString(line))
		}
		b.WriteString("</pre>\n")
	}
	b.WriteString("</section>\n")

	// Swimlane visualization card.
	b.WriteString("<section class=\"card\">\n")
	b.WriteString(`<div class="legend">
<span><i class="swatch" style="background:var(--bar)"></i>Completed</span>
<span><i class="swatch" style="background:#15803d;border:1px solid #4ade80"></i>Longest Valid Prefix</span>
<span><i class="swatch" style="background:#b91c1c;border:1px solid #fca5a5"></i>Blocked Next Op</span>
<span><i class="swatch" style="background:var(--indet-ok);border:1px dashed #5eead4"></i>Incomplete (linearized)</span>
<span><i class="swatch" style="background:var(--indet-omit);border:1px dashed #cbd5e1"></i>Incomplete (omitted / in-flight)</span>
</div>
`)

	if len(ops) == 0 {
		b.WriteString("<div style=\"color:var(--muted)\">(empty concurrent history)</div>\n")
	} else {
		for _, w := range workers {
			var wIndices []int
			for idx, op := range ops {
				if op.Worker == w {
					wIndices = append(wIndices, idx)
				}
			}
			slices.SortFunc(wIndices, func(a, b int) int {
				if ops[a].CallSeq != ops[b].CallSeq {
					if ops[a].CallSeq < ops[b].CallSeq {
						return -1
					}
					return 1
				}
				return a - b
			})

			fmt.Fprintf(&b, "<div class=\"lane\"><div class=\"lane-label\">W%d</div><div class=\"tracks\">\n", w)
			for _, idx := range wIndices {
				op := ops[idx]
				leftPct := float64(op.CallSeq-minSeq) * 100.0 / float64(span)
				var widthPct float64
				var interval string
				opClass := "op-complete"
				if op.Incomplete {
					widthPct = 100.0 - leftPct
					interval = fmt.Sprintf("[%d..?]", op.CallSeq)
					if orderPos[idx] > 0 || prefixPos[idx] > 0 {
						opClass = "op-indet-exec"
					} else {
						opClass = "op-indet-omit"
					}
				} else {
					end := max(op.ReturnSeq, op.CallSeq)
					widthPct = float64(end-op.CallSeq) * 100.0 / float64(span)
					interval = fmt.Sprintf("[%d..%d]", op.CallSeq, op.ReturnSeq)
					if prefixPos[idx] > 0 {
						opClass = "op-prefix-ok"
					} else if _, isBlocked := blockedErr[idx]; isBlocked {
						opClass = "op-blocked"
					}
				}
				if widthPct < 1.5 {
					widthPct = 1.5
				}
				if leftPct+widthPct > 100.0 {
					widthPct = 100.0 - leftPct
					if widthPct < 1.0 {
						widthPct = 1.0
						leftPct = 99.0
					}
				}

				tip := fmt.Sprintf("W%d op#%d %s %s", w, idx, interval, op.Desc)
				if pos := orderPos[idx]; pos > 0 {
					tip = fmt.Sprintf("#%d %s", pos, tip)
				} else if pos := prefixPos[idx]; pos > 0 {
					tip = fmt.Sprintf("prefix #%d %s", pos, tip)
				} else if bErr, isBlocked := blockedErr[idx]; isBlocked {
					tip = fmt.Sprintf("BLOCKED: %s (%s)", bErr, tip)
				} else if op.Incomplete {
					tip += " [INCOMPLETE]"
				}

				b.WriteString("<div class=\"track\">")
				fmt.Fprintf(&b, "<div class=\"op %s\" style=\"left:%.2f%%;width:%.2f%%\" title=\"%s\">",
					opClass, leftPct, widthPct, html.EscapeString(tip))
				if pos := orderPos[idx]; pos > 0 {
					fmt.Fprintf(&b, "<span class=\"witness\">#%d</span>", pos)
				} else if pos := prefixPos[idx]; pos > 0 {
					fmt.Fprintf(&b, "<span class=\"witness\">ok #%d</span>", pos)
				} else if _, isBlocked := blockedErr[idx]; isBlocked {
					b.WriteString("<span class=\"witness\">BLOCKED</span>")
				}
				fmt.Fprintf(&b, "%s %s</div></div>\n", html.EscapeString(interval), html.EscapeString(op.Desc))
			}
			b.WriteString("</div></div>\n")
		}
	}
	b.WriteString("</section>\n")

	// Tabular details for exact copy-paste inspection.
	if len(ops) > 0 {
		b.WriteString("<section class=\"card\">\n<table>\n<thead><tr><th>Op</th><th>Worker</th><th>Interval</th><th>Status</th><th>Description</th></tr></thead>\n<tbody>\n")
		for idx, op := range ops {
			interval := fmt.Sprintf("[%d..%d]", op.CallSeq, op.ReturnSeq)
			status := "completed"
			if op.Incomplete {
				interval = fmt.Sprintf("[%d..?]", op.CallSeq)
				if pos := orderPos[idx]; pos > 0 {
					status = fmt.Sprintf("incomplete (linearized #%d)", pos)
				} else if pos := prefixPos[idx]; pos > 0 {
					status = fmt.Sprintf("incomplete (longest prefix #%d)", pos)
				} else {
					status = "incomplete"
				}
			} else if pos := orderPos[idx]; pos > 0 {
				status = fmt.Sprintf("completed (#%d)", pos)
			} else if pos := prefixPos[idx]; pos > 0 {
				status = fmt.Sprintf("longest prefix (#%d)", pos)
			} else if bErr, isBlocked := blockedErr[idx]; isBlocked {
				status = fmt.Sprintf("blocked (%s)", bErr)
			}
			fmt.Fprintf(&b, "<tr><td>%d</td><td>W%d</td><td>%s</td><td>%s</td><td>%s</td></tr>\n",
				idx, op.Worker, html.EscapeString(interval), html.EscapeString(status), html.EscapeString(op.Desc))
		}
		b.WriteString("</tbody>\n</table>\n</section>\n")
	}

	b.WriteString("</div>\n</body>\n</html>\n")
	return b.String()
}

// WriteHTMLTimeline atomically writes a self-contained HTML timeline to path with 0600 permissions.
func WriteHTMLTimeline[M any](path, title string, prefixLogs []string, ops []Op[M], checked bool, res Result[M]) error {
	content := FormatHTMLTimeline(title, prefixLogs, ops, checked, res)
	return WriteHTMLFile(path, content)
}

// WriteHTMLFile atomically writes pre-rendered HTML content to path with 0600 permissions.
func WriteHTMLFile(path, content string) error {
	return WriteFile(path, ".homun-timeline-*.html", content)
}

// WriteFile writes content atomically to path (0600 permissions) using a sibling temp file.
func WriteFile(path, tmpPattern, content string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, tmpPattern)
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
