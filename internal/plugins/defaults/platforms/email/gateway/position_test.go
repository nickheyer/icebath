package gateway

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	emailconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/email/config"
)

// positioned returns a mailbox of a configured email link whose folder exists.
func positioned(t *testing.T) *mailbox {
	t.Helper()
	values := map[string]any{emailconfig.Address: "bot@example.com", emailconfig.Password: "secret", emailconfig.IMAPHost: "127.0.0.1",
		emailconfig.SMTPHost: "127.0.0.1"}
	cfg := gatewaytest.Config(t, emailconfig.Register, values)
	link, _ := gatewaytest.Link(t, cfg, gatewaytest.Platform(t, Register))
	if err := os.MkdirAll(link.Folder(), 0o700); err != nil {
		t.Fatal(err)
	}
	return &mailbox{link: link}
}

// A backup copies the mailbox folder one file at a time, in name order, while the mailbox runs; here the mail server changes the
// inbox's UIDVALIDITY after the first file is copied, and the copy is then put back the way a restore does. What the mailbox reads
// back must be a position it really kept: a UID of the old numbering paired with the new UIDVALIDITY makes it fetch, and act on,
// mail it already handled (or skip mail it never read).
func TestPositionCopiedFileByFileKeepsItsNumberWithItsValidity(t *testing.T) {
	m := positioned(t)
	if err := m.keep(5000, 1); err != nil {
		t.Fatal(err)
	}
	folder := m.link.Folder()
	entries, err := os.ReadDir(folder)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		if entry.Type().IsRegular() {
			names = append(names, entry.Name())
		}
	}
	slices.Sort(names)
	copied := map[string][]byte{}
	for i, name := range names {
		data, err := os.ReadFile(filepath.Join(folder, name))
		if err != nil {
			t.Fatal(err)
		}
		copied[name] = data
		if i == 0 {
			// The server renumbered the inbox: the mailbox moves to the new UIDNEXT under the new UIDVALIDITY.
			if err := m.keep(12, 2); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, data := range copied {
		if err := os.WriteFile(filepath.Join(folder, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	next, validity := m.place()
	if (next != 5000 || validity != 1) && (next != 12 || validity != 2) {
		t.Fatalf("the restored copy reads as next UID %d under UIDVALIDITY %d, a position the mailbox never kept (it kept 5000 under 1, "+
			"then 12 under 2)", next, validity)
	}
}

// A position kept without a UIDVALIDITY, as for a server that reports none, keeps the UIDVALIDITY kept before it.
func TestPositionWithoutValidityKeepsTheValidityBefore(t *testing.T) {
	m := positioned(t)
	if next, validity := m.place(); next != 0 || validity != 0 {
		t.Fatalf("a new mailbox reads as next UID %d under UIDVALIDITY %d, want nothing kept", next, validity)
	}
	if err := m.keep(7, 3); err != nil {
		t.Fatal(err)
	}
	if err := m.keep(9, 0); err != nil {
		t.Fatal(err)
	}
	if next, validity := m.place(); next != 9 || validity != 3 {
		t.Fatalf("the mailbox reads as next UID %d under UIDVALIDITY %d, want 9 under 3", next, validity)
	}
}

// TestPlaceFallsBackToLegacyNextAndValidity verifies upgrading from separate next/validity files keeps the mailbox position.
func TestPlaceFallsBackToLegacyNextAndValidity(t *testing.T) {
	m := positioned(t)
	if err := os.WriteFile(filepath.Join(m.link.Folder(), "next"), []byte("42\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.link.Folder(), "validity"), []byte("7\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if next, validity := m.place(); next != 42 || validity != 7 {
		t.Fatalf("legacy place = (%d, %d), want (42, 7)", next, validity)
	}
	if err := m.keep(43, 0); err != nil {
		t.Fatal(err)
	}
	if next, validity := m.place(); next != 43 || validity != 7 {
		t.Fatalf("after keep(43, 0) place = (%d, %d), want (43, 7)", next, validity)
	}
}
