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

// Catalog folders below the module root and the domain files a window speaks with: the terminal app's catalogs with the kit's domain
// file, and the host's catalogs with the domain file for a language's forms
const (
	appCatalogs  = "internal/languages/app/locales"
	hostCatalogs = "internal/languages/locales"
	kitDomain    = "kit"
	formsDomain  = "lang"
)

// A language with the catalogs a window speaks it with: the kit's catalog and the forms catalog, read from the module tree above the
// folder the test runs in
func carried(t *testing.T, id string) *base.Language {
	t.Helper()
	root, err := os.Getwd()
	if err != nil {
		t.Fatalf("the folder the test runs in can't be read: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(root, "go.mod")); err == nil {
			break
		}
		parent := filepath.Dir(root)
		if parent == root {
			t.Fatalf("no go.mod is above the folder the test runs in")
		}
		root = parent
	}
	known, ok := base.Describe(id)
	if !ok {
		t.Fatalf("%s is not a known language", id)
	}
	var layers []base.Catalog
	for _, file := range []struct{ folder, domain string }{{appCatalogs, kitDomain}, {hostCatalogs, formsDomain}} {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file.folder), id, file.domain+".yaml"))
		if err != nil {
			t.Fatalf("the %s catalog for %s can't be read: %v", file.domain, id, err)
		}
		catalog, err := base.Parse(data)
		if err != nil {
			t.Fatalf("the %s catalog for %s is invalid: %v", file.domain, id, err)
		}
		layers = append(layers, catalog)
	}
	return base.New(known, layers...)
}

// The commands a window gives when it takes a language: the setting changes for the cards and the raw text for the terminal
type spoken struct {
	settings []cards.SettingChangedMsg
	raw      []string
}

// Runs the command and every command it returns, like the UI loop, and keeps the setting changes for the cards and the raw text for the
// terminal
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

// A text a language says its own way, a function that says it in the window, and the words wanted
type saying struct {
	what string
	say  func() string
	want string
}

// After tui.Language the window speaks each of the sixteen languages icebath carries. The kit's messages, plurals with the language's
// forms, dates, sizes and lists come out in its words, and the cards get the language setting. A language written right to left makes the
// terminal stop ordering text itself, and a language written left to right after it makes the terminal order text again. The same
// language twice changes nothing, and English after them speaks English again
func TestTheWindowSpeaksTheLanguageItIsGiven(t *testing.T) {
	t.Cleanup(func() { lang.Use(base.English) })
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
			{"a day of a month", func() string { return lang.Window().DayMonth(may) }, "2. Mai"},
			{"a month of a year", func() string { return lang.Window().MonthYear(march) }, "Mär 2026"},
			{"a size", func() string { return lang.Window().Size(1536) }, "1,5 KB"},
			{"a list", func() string { return lang.Window().List("a", "b", "c") }, "a, b und c"},
		},
		"ru": {
			{"a day of a month", func() string { return lang.Window().DayMonth(may) }, "2 мая"},
			{"a month of a year", func() string { return lang.Window().MonthYear(may) }, "май 2026 г."},
			{"a plural for a few", func() string { return lang.N(2, "%s line", "%s lines", number(2)) }, "2 строки"},
			{"a plural of many", func() string { return lang.N(5, "%s line", "%s lines", number(5)) }, "5 строк"},
		},
		"ar": {
			{"a plural of two", func() string { return lang.N(2, "%s line", "%s lines", number(2)) }, "سطران"},
		},
		"ga": {
			{"a plural of many", func() string {
				return lang.N(7, "%s stashed message", "%s stashed messages", number(7))
			}, "7 dteachtaireacht curtha i leataobh"},
		},
		"hu": {
			{"a day of a month", func() string { return lang.Window().DayMonth(may) }, "máj. 2."},
			{"a month of a year", func() string { return lang.Window().MonthYear(may) }, "2026. máj."},
		},
		"ja": {
			{"a day of a month", func() string { return lang.Window().DayMonth(may) }, "5月2日"},
			{"a month of a year", func() string { return lang.Window().MonthYear(may) }, "2026年5月"},
		},
	}
	was := base.English
	for _, known := range base.Bundled() {
		if known.ID == "en" {
			continue
		}
		l := carried(t, known.ID)
		told := speak(l)
		if lang.Window() != l {
			t.Fatalf("after tui.Language(%s), the window language is %s", known.ID, lang.Window().ID())
		}
		if len(told.settings) != 1 || told.settings[0].Key != LanguageSetting || told.settings[0].Value != known.ID {
			t.Errorf("speaking %s told the cards %v, want the setting %s once with its id", known.ID, told.settings, LanguageSetting)
		}
		var bidi []string
		switch {
		case l.RightToLeft() && !was.RightToLeft():
			bidi = []string{explicitBidi}
		case was.RightToLeft() && !l.RightToLeft():
			bidi = []string{implicitBidi}
		}
		if len(told.raw) != len(bidi) || len(bidi) == 1 && told.raw[0] != bidi[0] {
			t.Errorf("speaking %s after %s wrote %q to the terminal, want %q", known.ID, was.ID(), told.raw, bidi)
		}
		for _, said := range []struct{ got, english string }{
			{lang.T("Nothing matches."), "Nothing matches."},
			{lang.N(3, "Copied %d line.", "Copied %d lines.", 3), "Copied 3 lines."},
			{lang.T("Press %s again to quit.", "ctrl+c"), "Press ctrl+c again to quit."},
			{lang.Window().Date(may), base.English.Date(may)},
		} {
			if said.got == "" || said.got == said.english {
				t.Errorf("the window speaking %s says %q as %q", known.ID, said.english, said.got)
			}
		}
		for _, said := range exact[known.ID] {
			if got := said.say(); got != said.want {
				t.Errorf("the window speaking %s says %s as %q, want %q", known.ID, said.what, got, said.want)
			}
		}
		if again := speak(l); len(again.settings) != 0 || len(again.raw) != 0 {
			t.Errorf("speaking %s a second time told %v and wrote %q, want nothing", known.ID, again.settings, again.raw)
		}
		was = l
	}
	told := speak(base.English)
	if lang.Window() != base.English || lang.T("Nothing matches.") != "Nothing matches." {
		t.Fatalf("after English the window speaks %s and says %q", lang.Window().ID(), lang.T("Nothing matches."))
	}
	if len(told.settings) != 1 || told.settings[0].Value != "en" {
		t.Errorf("speaking English again told the cards %v", told.settings)
	}
}
