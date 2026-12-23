package status

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/debug"
	"github.com/lotekrelay/icebath/v2/internal/status"
)

func TestSectionsDoNotSweepAndMarkOverduePastes(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	st := status.New(cfg)
	dg := debug.New(cfg, st)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	dg.Register(debug.Service{
		Name:  "testpaste",
		Title: "TestPaste",
		Site:  "paste.test",
		Owns:  func(address string) bool { return strings.HasPrefix(address, "https://paste.test/") },
		Delete: func(context.Context, *http.Client, string) error {
			t.Fatal("status report must not make network delete calls")
			return nil
		},
	})

	pendingDir := filepath.Join(dir, "pastes")
	if err := os.MkdirAll(pendingDir, 0o700); err != nil {
		t.Fatal(err)
	}
	entries := []map[string]any{
		{"address": "https://paste.test/overdue", "service": "testpaste", "title": "Overdue", "due": time.Now().Add(-time.Hour)},
		{"address": "https://paste.test/active", "service": "testpaste", "title": "Active", "due": time.Now().Add(time.Hour)},
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pendingDir, "pending.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	sections := report{debug: dg}.Sections(t.Context(), status.Ask{Depth: status.Full})
	if len(sections) != 1 || len(sections[0].Rows) < 1 {
		t.Fatalf("Sections returned %+v, want 1 section with shared row", sections)
	}
	shared := sections[0].Rows[0]
	if len(shared.Rows) != 2 {
		t.Fatalf("shared rows = %+v, want 2", shared.Rows)
	}
	if !strings.Contains(shared.Rows[0].Value, "deleting on the next sweep") {
		t.Errorf("overdue row value = %q, want 'deleting on the next sweep'", shared.Rows[0].Value)
	}
	if !strings.Contains(shared.Rows[1].Value, "deleted at ") {
		t.Errorf("active row value = %q, want 'deleted at '", shared.Rows[1].Value)
	}
}
