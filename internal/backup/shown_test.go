package backup

import (
	"path/filepath"
	"testing"
	"time"
)

// A name an archive chose reaches a client, a chat app or a log as one line with nothing that takes over what shows it.
func TestShownLeavesOneLineWithoutControls(t *testing.T) {
	for in, want := range map[string]string{
		"shared/notes.md":                         "shared/notes.md",
		"shared/\x1b[2Jnotes.md":                  "shared/notes.md",
		"shared/\x1b]0;title\x07notes.md":         "shared/notes.md",
		"shared/\u009b31mnotes.md":                "shared/notes.md",
		"shared/\xe2\x80\xaedm.seton":             "shared/dm.seton",
		"shared/notes\nRestored 9 files.":         "shared/notes Restored 9 files.",
		"shared/\tnotes\r\n.md":                   "shared/ notes .md",
		"shared/\U000E0041\U000E0042hidden.md":    "shared/hidden.md",
		"  shared/a  b.md  ":                      "shared/a b.md",
		"shared/\x00\x08\x7fnul.md":               "shared/nul.md",
		"profiles/default/caf\xc3\xa9 \U0001F600": "profiles/default/caf\xc3\xa9 \U0001F600",
	} {
		if got := Shown(in); got != want {
			t.Errorf("Shown(%q) = %q, want %q", in, got, want)
		}
	}
	if got := ShownAll(nil); got != nil {
		t.Errorf("ShownAll(nil) = %q, want nil", got)
	}
}

// A restore stages the files of a backup whose ID would show as something else under the time the backup was made, so no folder on
// this computer carries the control characters of an archive's ID.
func TestParkedDirIsNeverNamedForAnIDThatHidesControls(t *testing.T) {
	b := planHost(t)
	made := time.Date(2026, 12, 21, 3, 4, 5, 0, time.UTC)
	for id, want := range map[string]string{
		"backup-a":            "backup-a",
		"backup\x1b[2J":       made.Format(stamp),
		"backup\xe2\x80\xaea": made.Format(stamp),
		"backup\nsecond":      made.Format(stamp),
		"../escape":           made.Format(stamp),
		".hidden":             made.Format(stamp),
		"":                    made.Format(stamp),
	} {
		if got := filepath.Base(b.parkedDir(&Manifest{ID: id, Made: made})); got != want {
			t.Errorf("parkedDir(%q) is named %q, want %q", id, got, want)
		}
	}
}
