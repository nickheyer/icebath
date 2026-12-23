package languages

import (
	"testing"

	"golang.org/x/text/feature/plural"

	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// TestAnEntryIsJudgedByWhatItsKeyStandsFor verifies how agrees and English handle multiline,
// plural, and context-marked catalog keys.
func TestAnEntryIsJudgedByWhatItsKeyStandsFor(t *testing.T) {
	lines := "First line %s.\nSecond line."
	if english, isPlural := English(lines); isPlural || english != lines {
		t.Errorf("English(%q) = (%q, %v), want (%q, false)", lines, english, isPlural, lines)
	}
	if why, ok := agrees(lines, lang.Entry{Text: "Erste Zeile %s.\nZweite Zeile."}); !ok {
		t.Errorf("multiline entry rejected: %s", why)
	}
	forms := lang.Entry{Forms: map[plural.Form]string{plural.One: "%d Datei", plural.Other: "%d Dateien"}}
	if _, ok := agrees("%d file\n%d files", forms); ok {
		t.Error("plural forms accepted for non-plural multiline key")
	}
	key := lang.Key("%d files", "%d file", "", true, false)
	if english, isPlural := English(key); !isPlural || english != "%d files" {
		t.Errorf("English(%q) = (%q, %v), want (%q, true)", key, english, isPlural, "%d files")
	}
	if why, ok := agrees(key, forms); !ok {
		t.Errorf("plural entry rejected: %s", why)
	}
	if _, ok := agrees(key, lang.Entry{Text: "%d Dateien"}); ok {
		t.Error("singular text accepted for plural key")
	}
	broken := lang.Key("Removed %d files.\nThey are in the trash.", "Removed %d file.\nIt is in the trash.", "", true, false)
	if why, ok := agrees(broken, lang.Entry{Forms: map[plural.Form]string{plural.One: "%d Datei entfernt.\nSie ist im Papierkorb.",
		plural.Other: "%d Dateien entfernt.\nSie sind im Papierkorb."}}); !ok {
		t.Errorf("multiline plural entry rejected: %s", why)
	}
	context := lang.Key("Off\nfor now", "", "state", false, false)
	if english, isPlural := English(context); isPlural || english != "Off\nfor now" {
		t.Errorf("English(%q) = (%q, %v), want (%q, false)", context, english, isPlural, "Off\nfor now")
	}
}
