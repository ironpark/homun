package ui

import (
	"regexp"
	"slices"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/i18n"
	"github.com/ironpark/ggui/ui/theme"
)

func TestLanguageFallback(t *testing.T) {
	for _, tc := range []struct {
		prefs []string
		want  string
	}{
		{nil, "en"},
		{[]string{"fr-CA", "zh-TW"}, "en"},
		{[]string{"ko-KR", "ja-JP"}, "ko"},
		{[]string{"de", "ja_JP.UTF-8", "en-US"}, "ja"},
		{[]string{"en-GB", "ko"}, "en"},
	} {
		if got := i18n.Match(supportedLanguages, tc.prefs); got != tc.want {
			t.Errorf("preferences %q selected %q, want %q", tc.prefs, got, tc.want)
		}
	}
	if locale("ja").tr("custom trace label") != "custom trace label" {
		t.Fatal("untranslated labels should pass through")
	}
}

func TestTranslationFormats(t *testing.T) {
	format := regexp.MustCompile(`%[0-9]*[a-zA-Z]`)
	for _, labels := range []map[string]string{korean, japanese} {
		for key := range labels {
			for _, lang := range []locale{"ja", "ko"} {
				value := lang.tr(key)
				if value == key || value == "" || !slices.Equal(format.FindAllString(key, -1), format.FindAllString(value, -1)) {
					t.Errorf("missing or invalid %s translation for %q: %q", lang, key, value)
				}
			}
		}
	}
}

func TestJapaneseNavigation(t *testing.T) {
	var m *model
	p := ggui.ProbeBuilder(func() ggui.Widget {
		doc := DemoDocument()
		doc.Language = "ja"
		m = newModel(doc)
		return theme.Provide(appTheme(m), buildView(m))
	}, ggui.Sz(1280, 900))
	defer p.Close()
	p.StrictDiagnostics(t)
	p.Frame()
	p.Tap("並行処理")
	p.Tap("ロック")
	if p.Read(m.SchedFilter) != "Locks" {
		t.Fatal("Japanese filter changed the canonical key")
	}
	p.Tap("한국어")
	p.Tap("English")
	p.Tap("日本語")
	if p.Read(m.SchedFilter) != "Locks" || p.Read(m.Tab) != 4 || p.Read(m.Language) != "ja" {
		t.Fatal("language switch lost the selected filter or tab")
	}
}
