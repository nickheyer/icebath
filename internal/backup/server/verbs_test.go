package server

import (
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/backup"
)

func TestRestoreTextSeparatesPreservedLocalFilesAndRelinkedSentence(t *testing.T) {
	kept := []backup.KeptFile{
		{Member: "shared/local.key", How: backup.KeptLocal},
		{Member: "shared/alias", How: backup.KeptCopy},
	}
	_, wantRelinked := backup.Relinked(kept)
	if wantRelinked == "" {
		t.Fatal("expected non-empty Relinked sentence")
	}
	text := restoreText(backup.Outcome{
		Written: 2,
		Scope:   backup.Scope{Shared: true},
		Kept:    kept,
	})
	lines := strings.Split(text, "\n")
	if !slices.Contains(lines, "Preserved 1 local file.") {
		t.Fatalf("restore text missing preserved line:\n%s", text)
	}
	if !slices.Contains(lines, wantRelinked) {
		t.Fatalf("restore text missing relinked sentence as its own line:\n%s", text)
	}
}

// A restore summary lists each parked file with where it belongs, where it is staged and how to place it, without the control
// sequences, line breaks, bidirectional controls and hidden tags an untrusted archive can put in a member name, and the failed and
// shrunken lines the same way.
func TestRestoreTextListsParkedFilesWithoutControlSequences(t *testing.T) {
	reason := "No feature uses this path. Move the file into place manually if you trust the backup source."
	text := restoreText(backup.Outcome{
		Written: 2,
		Scope:   backup.Scope{Shared: true},
		Parked: []backup.Parked{
			{Path: "/home/user-a/.bashrc", Staged: "/data/restored-outside/backup-a/outside/home/.bashrc", Reason: reason},
			{Path: "/home/user-a/\x1b[2Jnotes", Staged: "/data/restored-outside/backup-a/outside/home/\x1b[2Jnotes", Reason: reason},
			{Path: "/home/user-a/forged\nRestored 900 files.", Staged: "/data/x/forged\xe2\x80\xaenotes", Reason: reason},
		},
		Failed: []string{"shared/\x1b]0;owned\x07title: destination path is a directory"},
		Fewer:  []string{"shared/\u009b31mstate.db has 1 note now, 9 before."},
	})
	want := []string{
		"Restored 2 files (shared data).",
		"shared/state.db has 1 note now, 9 before.",
		"1 file could not be written:",
		"  shared/title: destination path is a directory",
		backup.Staging(3),
		"  /home/user-a/.bashrc is staged at /data/restored-outside/backup-a/outside/home/.bashrc. " + reason,
		"  /home/user-a/notes is staged at /data/restored-outside/backup-a/outside/home/notes. " + reason,
		"  /home/user-a/forged Restored 900 files. is staged at /data/x/forgednotes. " + reason,
	}
	if text != strings.Join(want, "\n") {
		t.Errorf("restore summary =\n%q\nwant\n%q", text, strings.Join(want, "\n"))
	}
	if strings.ContainsAny(text, "\x1b\x07\u009b\xe2\x80\xae") {
		t.Errorf("restore summary keeps a control character: %q", text)
	}
}

// Every answer of /backup and /snapshot, errors included, reaches a chat or a client without control sequences, whatever name an
// archive or a caller put in it.
func TestVerbsAnswerWithoutControlSequences(t *testing.T) {
	v := &Verbs{}
	_, err := v.Run(t.Context(), From{Here: true}, Command, "frobnicate\x1b[2J")
	if err == nil || strings.Contains(err.Error(), "\x1b") {
		t.Fatalf("/backup with an unknown verb holding an escape sequence = %v, want a refusal without it", err)
	}
	said := verdictText("/tmp/\x1b[31mred.zip", backup.Verdict{Manifest: &backup.Manifest{}, Signer: backup.Unsigned,
		Problems: []string{"Backup contains unlisted file \x1b[2Jx."}})
	if strings.Contains(said, "\x1b") || !strings.Contains(said, "/tmp/red.zip") || !strings.Contains(said, "unlisted file x.") {
		t.Fatalf("verdictText = %q, want the archive and its problem without escape sequences", said)
	}
}
