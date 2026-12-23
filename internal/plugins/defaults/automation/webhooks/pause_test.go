package webhooks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	webhooksconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/server"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	internalserver "github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// TestHoldsReportsUnreadFolderAndCount verifies that Holds names the held folder when an unread event exists and uses the plain text when none does.
func TestHoldsReportsUnreadFolderAndCount(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")

	cfg := config.New(dir)
	webhooksconfig.Register(cfg)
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

	host := runner.New(cfg, nil, &sessions.Registry{}, nil)
	t.Cleanup(func() { host.Close() })
	hooks := server.Register(&internalserver.Registry{}, cfg, host)
	h := held{hooks: hooks}

	const plainResume = "Events received while paused are queued and processed oldest first when pause is lifted."

	// With no unread events, Holds returns the plain description and count 0.
	got := h.Holds(cfg)
	if len(got) != 1 || got[0].Title != "Webhooks" || got[0].Waiting != 0 || got[0].Resume != plainResume {
		t.Fatalf("Holds(empty) = %+v, want Waiting=0 and plain Resume", got)
	}

	// Create an unreadable *.json directory and run a replay so hooks records it as unread.
	heldDir := filepath.Join(cfg.ProfileDir("default"), "webhooks", "held")
	badPath := filepath.Join(heldDir, "stuck.json")
	if err := os.MkdirAll(badPath, 0o755); err != nil {
		t.Fatal(err)
	}
	hooks.RunHeld(t.Context(), cfg.Profile())

	got = h.Holds(cfg)
	wantFolder := fsx.Tilde(heldDir)
	if len(got) != 1 || got[0].Waiting != 1 {
		t.Fatalf("Holds(unread) = %+v, want Waiting=1", got)
	}
	if !strings.Contains(got[0].Resume, wantFolder) || !strings.Contains(got[0].Resume, "One queued event could not be read") {
		t.Fatalf("Holds(unread).Resume = %q, want mention of %q and unread event", got[0].Resume, wantFolder)
	}

	// Removing the directory and replaying clears the unread state back to plain text.
	if err := os.RemoveAll(badPath); err != nil {
		t.Fatal(err)
	}
	hooks.RunHeld(t.Context(), cfg.Profile())

	got = h.Holds(cfg)
	if len(got) != 1 || got[0].Waiting != 0 || got[0].Resume != plainResume {
		t.Fatalf("Holds(cleared) = %+v, want Waiting=0 and plain Resume", got)
	}

	// A queued event file reports both its count and byte usage in Holds.
	queuedFile := filepath.Join(heldDir, "queued.json")
	payload := []byte(`{"hook":"build","id":"1","entry":"queued","body":"e30="}`)
	if err := os.WriteFile(queuedFile, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	got = h.Holds(cfg)
	if len(got) != 1 || got[0].Waiting != 1 || !strings.Contains(got[0].Resume, "1 event") || !strings.Contains(got[0].Resume, "56 bytes)") {
		t.Fatalf("Holds(queued) = %+v, want Waiting=1 with count and bytes", got)
	}
}
