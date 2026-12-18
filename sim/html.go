package sim

import (
	"encoding/json"
	"fmt"
	"html"
	"strings"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/internal/tape"
)

// AttachTrace registers lazy HTML (HOMUN_HTML_TIMELINE) and JSON (HOMUN_TRACE_JSON) trace
// exporters on t for this Network. Call AttachTrace once per iteration (for example in
// stateful.Config.AfterStep or right after creating Network); snapshotting and formatting
// are deferred until the final shrunk failure reported to *testing.T, capturing the complete
// sealed trace (including the failing step) and embedding the final v1: replay token and
// failure summary so the exported JSON opens directly in `homun ui`.
func (n *Network[M]) AttachTrace(t *homun.T, title string) {
	if t == nil || n == nil {
		return
	}
	renderHTML := func(propTitle, replayToken, failure string) string {
		effective := title
		if effective == "" {
			effective = propTitle
		}
		return FormatHTMLTraceSnapshot(n.TraceSnapshot(), effective, failure, replayToken)
	}
	if tape.AttachHTMLTimelineWithPriority != nil {
		tape.AttachHTMLTimelineWithPriority(t, 10, renderHTML)
	} else if tape.AttachHTMLTimelineWithMeta != nil {
		tape.AttachHTMLTimelineWithMeta(t, renderHTML)
	} else {
		t.AttachHTMLTimeline(func(propTitle string) string {
			return renderHTML(propTitle, "", "")
		})
	}
	renderJSON := func(propTitle, replayToken, failure string) ([]byte, error) {
		out := n.TraceSnapshot()
		if title != "" {
			out.Title = title
		} else if out.Title == "" {
			out.Title = propTitle
		}
		out.ReplayToken = replayToken
		out.Failure = failure
		return json.MarshalIndent(out, "", "  ")
	}
	if tape.AttachTraceSection != nil {
		tape.AttachTraceSection(t, "dst", renderJSON)
	} else {
		t.AttachTraceJSON(renderJSON)
	}
}

// FormatHTMLTrace renders a self-contained, zero-dependency, XSS-escaped HTML swimlane
// viewer of the Network's sealed trace events. Call Settle() first to flush newly sent messages.
func (n *Network[M]) FormatHTMLTrace(title, failure, replayToken string) string {
	return FormatHTMLTraceSnapshot(n.TraceSnapshot(), title, failure, replayToken)
}

// FormatHTMLTraceSnapshot renders a self-contained HTML swimlane report from a TraceSnapshot.
func FormatHTMLTraceSnapshot(snap TraceSnapshot, title, failure, replayToken string) string {
	if title == "" {
		title = snap.Title
	}
	if title == "" {
		title = "homun sim DST trace"
	}
	if failure == "" {
		failure = snap.Failure
	}
	if replayToken == "" {
		replayToken = snap.ReplayToken
	}

	var b strings.Builder
	b.WriteString(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>`)
	b.WriteString(html.EscapeString(title))
	b.WriteString(`</title>
<style>
  :root { color-scheme: dark; --bg:#0d1117; --card:#161b22; --muted:#21262d; --border:#30363d; --fg:#e6edf3; --sub:#8b949e; --sky:#38bdf8; --emerald:#10b981; --amber:#f59e0b; --rose:#f43f5e; --violet:#a855f7; }
  * { box-sizing: border-box; }
  body { margin: 0; padding: 24px; background: var(--bg); color: var(--fg); font: 13px/1.5 ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; }
  .wrap { max-width: 1180px; margin: 0 auto; }
  h1 { margin: 0 0 8px; font-size: 18px; font-family: system-ui, -apple-system, sans-serif; }
  .callout { margin: 12px 0; padding: 12px 14px; border-left: 3px solid var(--rose); background: rgba(244,63,94,.10); border-radius: 6px; color: #fecdd3; }
  .stats { display: flex; flex-wrap: wrap; gap: 10px; margin: 14px 0; }
  .stat { background: var(--card); border: 1px solid var(--border); border-radius: 6px; padding: 6px 12px; color: var(--sub); }
  .stat strong { color: var(--fg); margin-left: 6px; }
  .repro { background: var(--card); border: 1px solid var(--border); border-radius: 6px; padding: 10px 12px; margin: 12px 0; overflow-x: auto; color: var(--sub); }
  table { width: 100%; border-collapse: collapse; background: var(--card); border: 1px solid var(--border); border-radius: 8px; overflow: hidden; }
  th, td { text-align: left; padding: 7px 10px; border-bottom: 1px solid var(--border); vertical-align: top; }
  th { background: var(--muted); color: var(--sub); font-size: 11px; text-transform: uppercase; letter-spacing: .04em; }
  .kind { display: inline-block; padding: 1px 6px; border-radius: 4px; font-size: 11px; font-weight: 600; }
  .k-send { background: rgba(56,189,248,.16); color: var(--sky); }
  .k-deliver, .k-heal, .k-restart { background: rgba(16,185,129,.16); color: var(--emerald); }
  .k-drop, .k-cut, .k-crash { background: rgba(244,63,94,.16); color: var(--rose); }
  .k-delay, .k-advance { background: rgba(245,158,11,.16); color: var(--amber); }
  .k-dup { background: rgba(168,85,247,.16); color: var(--violet); }
  .muted { color: var(--sub); }
</style>
</head>
<body>
<div class="wrap">
<h1>`)
	b.WriteString(html.EscapeString(title))
	b.WriteString("</h1>\n")

	if failure != "" {
		b.WriteString(`<div class="callout"><strong>Failure:</strong> `)
		b.WriteString(html.EscapeString(failure))
		b.WriteString("</div>\n")
	}

	droppedTotal := snap.Stats.Dropped + snap.Stats.DroppedCut + snap.Stats.DroppedCrashed + snap.Stats.DroppedFull
	fmt.Fprintf(&b, `<div class="stats">
  <div class="stat">Nodes<strong>%d</strong></div>
  <div class="stat">Events<strong>%d</strong></div>
  <div class="stat">Sent<strong>%d</strong></div>
  <div class="stat">Delivered<strong>%d</strong></div>
  <div class="stat">Dropped<strong>%d</strong></div>
  <div class="stat">Cuts<strong>%d</strong></div>
  <div class="stat">Heals<strong>%d</strong></div>
  <div class="stat">Crashes<strong>%d</strong></div>
</div>
`, len(snap.Nodes), len(snap.Events), snap.Stats.Sent, snap.Stats.Delivered, droppedTotal, snap.Stats.Cuts, snap.Stats.Heals, snap.Stats.Crashes)

	if replayToken != "" {
		b.WriteString(`<div class="repro">HOMUN_REPLAY=`)
		b.WriteString(html.EscapeString(replayToken))
		b.WriteString(" go test ./...</div>\n")
	}
	if snap.OmittedEvents > 0 {
		fmt.Fprintf(&b, `<p class="muted">... (%d trace events omitted)</p>`+"\n", snap.OmittedEvents)
	}

	b.WriteString("<table>\n<thead><tr><th>#</th><th>Time</th><th>Kind</th><th>Env</th><th>Route</th><th>Detail</th></tr></thead>\n<tbody>\n")
	for i, ev := range snap.Events {
		cls := htmlKindClass(ev.Kind)
		envStr := ""
		if ev.ID > 0 {
			envStr = fmt.Sprintf("#%d", ev.ID)
			if ev.DupOf > 0 {
				envStr += fmt.Sprintf(" (dup #%d)", ev.DupOf)
			}
		}
		route := ""
		if ev.From != "" && ev.To != "" {
			route = fmt.Sprintf("%s -> %s", sanitizeTraceToken(string(ev.From)), sanitizeTraceToken(string(ev.To)))
			if ev.LinkSeq > 0 {
				route += fmt.Sprintf("#%d", ev.LinkSeq)
			}
		} else if ev.From != "" {
			route = sanitizeTraceToken(string(ev.From))
		}
		fmt.Fprintf(&b, `<tr><td class="muted">%d</td><td class="muted">+%s</td><td><span class="kind %s">%s</span></td><td>%s</td><td>%s</td><td>%s</td></tr>`+"\n",
			i,
			html.EscapeString(ev.At.String()),
			cls,
			html.EscapeString(string(ev.Kind)),
			html.EscapeString(envStr),
			html.EscapeString(route),
			html.EscapeString(sanitizeTraceToken(ev.Detail)),
		)
	}
	b.WriteString("</tbody>\n</table>\n</div>\n</body>\n</html>\n")
	return b.String()
}

func htmlKindClass(k TraceKind) string {
	switch k {
	case EventSend:
		return "k-send"
	case EventDeliver:
		return "k-deliver"
	case EventHeal:
		return "k-heal"
	case EventRestart:
		return "k-restart"
	case EventDuplicate:
		return "k-dup"
	case EventDelay:
		return "k-delay"
	case EventAdvance:
		return "k-advance"
	case EventCut:
		return "k-cut"
	case EventCrash:
		return "k-crash"
	default:
		return "k-drop"
	}
}
