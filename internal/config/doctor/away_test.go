package doctor

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
)

// TestEntryOfSomethingAwayIsKept checks that a table entry whose key the entry names do not list now is reported without a repair when
// the table says it may be listed again once something that is not running runs (Entry.Away), such as the place of a chat app of an
// extension that is stopped, whose entry turns tools off there; and that any other unknown key keeps the owner's repair that removes it.
func TestEntryOfSomethingAwayIsKept(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: "demo", Title: "Demo", Settings: []config.Setting{
		{Key: "demo.places", Title: "Places", Default: map[string]any{}, Empty: true, Entry: &config.Entry{Noun: "place",
			Names:  func() []config.Option { return []config.Option{{Value: "cli"}} },
			Away:   func(_ *config.Config, name string) bool { return name == "chatapp" },
			Fields: []config.Setting{{Key: "off", Title: "Turned off", Default: []string{}}}}},
	}}})
	path := filepath.Join(dir, "profiles", "default", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("demo:\n  places:\n    chatapp:\n      off: [terminal]\n    clii:\n      off: [terminal]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if got := cfg.ProfileDir("default"); filepath.Clean(got) != filepath.Dir(path) {
		t.Fatalf("profile folder = %s, want %s", got, filepath.Dir(path))
	}
	found, err := keys(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]doctor.Finding{}
	for _, finding := range found {
		byKey[finding.Key] = finding
	}
	kept, ok := byKey["entry:demo.places.chatapp@profile"]
	if !ok || kept.Repair != nil || kept.Status != doctor.Note {
		t.Errorf("entry of a chat app that is away: finding %+v, found %t, want a note without a repair", kept, ok)
	}
	typo, ok := byKey["entry:demo.places.clii@profile"]
	if !ok || typo.Repair == nil {
		t.Errorf("entry nothing could list: finding %+v, found %t, want the owner's finding with a repair", typo, ok)
	}
}
