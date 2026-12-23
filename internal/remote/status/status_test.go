package status

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/remote"
	"github.com/lotekrelay/icebath/v2/internal/status"
)

// TestTheServerSectionSaysWhichServerTheProfileUses verifies the row of the server section when no server is saved, when one is saved
// with its password as a secret, when it is reached over plain HTTP and when it cannot be read.
func TestTheServerSectionSaysWhichServerTheProfileUses(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	rm := remote.New(cfg)
	r := report{remote: rm}
	ask := func(depth status.Depth) []status.Section {
		return r.Sections(context.Background(), status.Ask{Config: cfg, Depth: depth})
	}
	if sections := ask(status.Brief); sections != nil {
		t.Errorf("brief sections with no saved server = %+v, want none", sections)
	}
	sections := ask(status.Full)
	if len(sections) != 1 || sections[0].Name != status.Server || sections[0].Rows[0].Value != "This server" {
		t.Fatalf("full sections with no saved server = %+v", sections)
	}
	if err := rm.Save("default", "https://icebath:secret@icebath.example.com"); err != nil {
		t.Fatal(err)
	}
	row := ask(status.Brief)[0].Rows[0]
	if row.Value != "Another server at https://icebath.example.com" || row.Mark != status.Plain || len(row.Rows) != 1 ||
		row.Rows[0].Secret != "secret" || strings.Contains(row.Value+strings.Join(row.Notes, " "), "secret") {
		t.Fatalf("row for a saved server = %+v", row)
	}
	if err := rm.Save("default", "http://icebath:secret@192.168.1.20:7433"); err != nil {
		t.Fatal(err)
	}
	if row := ask(status.Full)[0].Rows[0]; row.Mark != status.Warn || !strings.Contains(strings.Join(row.Notes, " "), "plain HTTP") {
		t.Fatalf("row for a server over plain HTTP = %+v", row)
	}
	path, _ := remote.Path(cfg.Dir(), "default")
	if err := os.WriteFile(path, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if row := ask(status.Brief)[0].Rows[0]; row.Value != "Unreadable" || row.Mark != status.Bad {
		t.Fatalf("row for an unreadable saved server = %+v", row)
	}
}
