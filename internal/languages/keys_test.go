package languages

import (
	"testing"

	"golang.org/x/text/feature/plural"

	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// A catalog entry is judged by what its key stands for, as lang.Parts reads it: words under a key of two lines are the words of a text, the
// forms of a plural belong under a key with the plural mark alone, and a key of a context with a line break stands for its English
func TestAnEntryIsJudgedByWhatItsKeyStandsFor(t *testing.T) {
	lines := "First line %s.\nSecond line."
	if english, isPlural := English(lines); isPlural || english != lines {
		t.Errorf("%q reads as %q, plural %v", lines, english, isPlural)
	}
	if why, ok := agrees(lines, lang.Entry{Text: "Erste Zeile %s.\nZweite Zeile."}); !ok {
		t.Errorf("the words of a text of two lines are refused: %s", why)
	}
	forms := lang.Entry{Forms: map[plural.Form]string{plural.One: "%d Datei", plural.Other: "%d Dateien"}}
	if _, ok := agrees("%d file\n%d files", forms); ok {
		t.Error("the forms of a plural are taken under a key of two lines, which is no plural")
	}
	key := lang.Key("%d files", "%d file", "", true, false)
	if english, isPlural := English(key); !isPlural || english != "%d files" {
		t.Errorf("%q reads as %q, plural %v", key, english, isPlural)
	}
	if why, ok := agrees(key, forms); !ok {
		t.Errorf("the forms of a plural are refused: %s", why)
	}
	if _, ok := agrees(key, lang.Entry{Text: "%d Dateien"}); ok {
		t.Error("the words of a text are taken under the key of a plural")
	}
	broken := lang.Key("Removed %d files.\nThey are in the trash.", "Removed %d file.\nIt is in the trash.", "", true, false)
	if why, ok := agrees(broken, lang.Entry{Forms: map[plural.Form]string{plural.One: "%d Datei entfernt.\nSie ist im Papierkorb.",
		plural.Other: "%d Dateien entfernt.\nSie sind im Papierkorb."}}); !ok {
		t.Errorf("the forms of a plural whose forms hold line breaks are refused: %s", why)
	}
	context := lang.Key("Off\nfor now", "", "state", false, false)
	if english, isPlural := English(context); isPlural || english != "Off\nfor now" {
		t.Errorf("%q reads as %q, plural %v", context, english, isPlural)
	}
}
