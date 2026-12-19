package ui

import (
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui/theme"
)

func TestGoParts(t *testing.T) {
	const src = "if value := read(42); value != nil {\n\t// 한글\n\tprintln(\"ok\", `two\nlines`)\n}"
	for _, th := range []*theme.Theme{theme.Dark(), theme.Default()} {
		green, blue, amber, _, violet, slate := palette(th)
		want := map[string]any{"if": violet, "read": blue, "42": amber, "// 한글": slate, "\"ok\"": green, "`two\nlines`": green}
		var got strings.Builder
		for _, part := range goParts(src, th) {
			got.WriteString(part.text)
			if ink, ok := want[part.text]; ok {
				if ink != part.ink {
					t.Errorf("unexpected color for %q", part.text)
				}
				delete(want, part.text)
			}
		}
		if got.String() != src || len(want) != 0 {
			t.Fatalf("rendered %q, missing %v", got.String(), want)
		}
	}
	if got := dedent("\t\tfoo()\n\n\t\t\tbar()"); got != "foo()\n\n\tbar()" {
		t.Fatalf("indentation: %q", got)
	}
}

func TestCommandParts(t *testing.T) {
	for _, cmd := range []string{"go test ./...", "HOMUN_REPLAY=" + shellToken("with ' quotes") + " go test ./...", "homun replay v1:123"} {
		var got strings.Builder
		for _, part := range commandParts(cmd, theme.Dark()) {
			got.WriteString(part.text)
		}
		if got.String() != cmd {
			t.Fatalf("rendered %q, want %q", got.String(), cmd)
		}
	}
}

func TestGoPanelCopiesSelectedSource(t *testing.T) {
	lines := []string{"\t// first", "\twrite(1)", "\twrite(2)", "\twrite(3)", "\twrite(4)", "\t// last"}
	var selected *ggui.StateValue[snippet]
	p := ggui.ProbeBuilder(func() ggui.Widget {
		m := newModel(&Document{sources: map[string][]string{"store/db.go": lines}})
		selected = ggui.State(snippet{location: "store/db.go:1"})
		return theme.Provide(m.Theme, m.goPanel(selected))
	}, ggui.Sz(400, 300))
	defer p.Close()
	p.Frame()
	p.Tap("Copy store/db.go:1")
	if got := p.Clipboard().Read(); got != strings.Join(lines[:3], "\n") {
		t.Fatalf("first excerpt: %q", got)
	}
	p.Set(selected, snippet{location: "store/db.go:6"})
	p.Frame()
	p.Tap("Copy store/db.go:6")
	if got := p.Clipboard().Read(); got != strings.Join(lines[3:], "\n") {
		t.Fatalf("last excerpt: %q", got)
	}
}
