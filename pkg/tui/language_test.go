package tui

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	base "github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Catalog directories relative to the module root and the domain files loaded for UI tests.
const (
	appCatalogs  = "internal/languages/app/locales"
	hostCatalogs = "internal/languages/locales"
	kitDomain    = "kit"
	formsDomain  = "lang"
)

// carried loads a bundled language with the kit and lang locale catalogs from the module root.
func carried(t *testing.T, id string) *base.Language {
	t.Helper()
	root, err := os.Getwd()
	if err != nil {
		t.Fatalf("failed to read working directory: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(root, "go.mod")); err == nil {
			break
		}
		parent := filepath.Dir(root)
		if parent == root {
			t.Fatalf("go.mod not found above working directory")
		}
		root = parent
	}
	known, ok := base.Describe(id)
	if !ok {
		t.Fatalf("unknown language: %s", id)
	}
	var layers []base.Catalog
	for _, file := range []struct{ folder, domain string }{{appCatalogs, kitDomain}, {hostCatalogs, formsDomain}} {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file.folder), id, file.domain+".yaml"))
		if err != nil {
			t.Fatalf("failed to read %s catalog for %s: %v", file.domain, id, err)
		}
		catalog, err := base.Parse(data)
		if err != nil {
			t.Fatalf("invalid %s catalog for %s: %v", file.domain, id, err)
		}
		layers = append(layers, catalog)
	}
	return base.New(known, layers...)
}

// spoken collects card setting changes and raw terminal sequences emitted by a language switch.
type spoken struct {
	settings []cards.SettingChangedMsg
	raw      []string
}

// run recursively executes cmd like the UI loop and records SettingChangedMsg and RawMsg outputs.
func (s *spoken) run(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, each := range msg {
			s.run(each)
		}
	case cards.SettingChangedMsg:
		s.settings = append(s.settings, msg)
	case tea.RawMsg:
		if text, ok := msg.Msg.(string); ok {
			s.raw = append(s.raw, text)
		}
	}
}

// saying pairs a test description, a localized formatter call, and the expected output.
type saying struct {
	what string
	say  func() string
	want string
}

// Verify tui.Language switches the window across all bundled languages, updating translations, plurals, dates, sizes, lists, and terminal bidi mode.
func TestTheWindowSpeaksTheLanguageItIsGiven(t *testing.T) {
	t.Cleanup(func() { lang.Use(base.English()) })
	m := &model{kit: &Kit{WM: wm.New(), shared: &shared{settings: map[string]string{}}}}
	speak := func(l *base.Language) spoken {
		var told spoken
		_, cmd := m.Update(Language(l)())
		told.run(cmd)
		return told
	}
	may, march := time.Date(2026, time.May, 2, 9, 30, 0, 0, time.UTC), time.Date(2026, time.March, 14, 0, 0, 0, 0, time.UTC)
	number := func(n int) string { return lang.Window().Number(n) }
	exact := map[string][]saying{
		"de": {
			{"day and month", func() string { return lang.Window().DayMonth(may) }, "2. Mai"},
			{"month and year", func() string { return lang.Window().MonthYear(march) }, "Mär 2026"},
			{"byte size", func() string { return lang.Window().Size(1536) }, "1,5 KB"},
			{"list", func() string { return lang.Window().List("a", "b", "c") }, "a, b und c"},
		},
		"ru": {
			{"day and month", func() string { return lang.Window().DayMonth(may) }, "2 мая"},
			{"month and year", func() string { return lang.Window().MonthYear(may) }, "май 2026 г."},
			{"few plural", func() string { return lang.N(2, "%s line", "%s lines", number(2)) }, "2 строки"},
			{"many plural", func() string { return lang.N(5, "%s line", "%s lines", number(5)) }, "5 строк"},
		},
		"ar": {
			{"dual plural", func() string { return lang.N(2, "%s line", "%s lines", number(2)) }, "سطران"},
		},
		"ga": {
			{"many plural", func() string {
				return lang.N(7, "%s stashed message", "%s stashed messages", number(7))
			}, "7 dteachtaireacht curtha i leataobh"},
		},
		"hu": {
			{"day and month", func() string { return lang.Window().DayMonth(may) }, "máj. 2."},
			{"month and year", func() string { return lang.Window().MonthYear(may) }, "2026. máj."},
		},
		"ja": {
			{"day and month", func() string { return lang.Window().DayMonth(may) }, "5月2日"},
			{"month and year", func() string { return lang.Window().MonthYear(may) }, "2026年5月"},
		},
	}
	was := base.English()
	for _, known := range base.Bundled() {
		if known.ID == "en" {
			continue
		}
		l := carried(t, known.ID)
		told := speak(l)
		if lang.Window() != l {
			t.Fatalf("after tui.Language(%s), window language = %s", known.ID, lang.Window().ID())
		}
		if len(told.settings) != 1 || told.settings[0].Key != LanguageSetting || told.settings[0].Value != known.ID {
			t.Errorf("switching to %s emitted %v, want single %s setting", known.ID, told.settings, LanguageSetting)
		}
		var bidi []string
		switch {
		case l.RightToLeft() && !was.RightToLeft():
			bidi = []string{explicitBidi}
		case was.RightToLeft() && !l.RightToLeft():
			bidi = []string{implicitBidi}
		}
		if len(told.raw) != len(bidi) || len(bidi) == 1 && told.raw[0] != bidi[0] {
			t.Errorf("switching %s -> %s wrote %q, want %q", was.ID(), known.ID, told.raw, bidi)
		}
		for _, said := range []struct{ got, english string }{
			{lang.T("Nothing matches."), "Nothing matches."},
			{lang.N(3, "Copied %d line.", "Copied %d lines.", 3), "Copied 3 lines."},
			{lang.T("Press %s again to quit.", "ctrl+c"), "Press ctrl+c again to quit."},
			{lang.Window().Date(may), base.English().Date(may)},
		} {
			if said.got == "" || said.got == said.english {
				t.Errorf("language %s translated %q as %q", known.ID, said.english, said.got)
			}
		}
		for _, said := range exact[known.ID] {
			if got := said.say(); got != said.want {
				t.Errorf("language %s formatted %s as %q, want %q", known.ID, said.what, got, said.want)
			}
		}
		if again := speak(l); len(again.settings) != 0 || len(again.raw) != 0 {
			t.Errorf("repeating %s emitted %v and wrote %q, want none", known.ID, again.settings, again.raw)
		}
		was = l
	}
	told := speak(base.English())
	if lang.Window() != base.English() || lang.T("Nothing matches.") != "Nothing matches." {
		t.Fatalf("after English reset, window language = %s and text = %q", lang.Window().ID(), lang.T("Nothing matches."))
	}
	if len(told.settings) != 1 || told.settings[0].Value != "en" {
		t.Errorf("switching back to English emitted %v", told.settings)
	}
}
