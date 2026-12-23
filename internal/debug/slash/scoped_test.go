package slash

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/debug"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/status"
)

// TestAFullReportForAConnectionHeldToOneProfileHoldsItsOwnLogs verifies that /debug full and /debug local, run from one of icebath's
// own clients on a connection held to one profile, prepare a report with the logs inside that profile's folder alone, as LogsService
// gives such a connection, while the same client connected for every profile also gets the shared logs.
func TestAFullReportForAConnectionHeldToOneProfileHoldsItsOwnLogs(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	st := status.New(cfg)
	c := &commands{debug: debug.New(cfg, st), made: map[string]prepared{}}
	ticketed := servertest.Ticketed(t, cfg)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	logs := twoLogs{mine: filepath.Join(cfg.ProfileDir("default"), "logs", "own.log"), shared: filepath.Join(dir, "logs", "shared.log")}
	for path, text := range map[string]string{logs.mine: "own line\n", logs.shared: "every profile line\n"} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	st.Register(logs)

	// The check runs on the test server's request goroutine, so it reports with Errorf, never Fatal.
	ticketed("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		full, err := c.run(ctx, &slash.Call{Platform: "tui", Config: cfg, SessionID: "held", Argument: "full"})
		if err != nil || !strings.Contains(full, "Profile log") || strings.Contains(full, "Shared log") {
			t.Errorf("/debug full on a connection held to one profile = %q, %v, want the profile log alone", full, err)
		}
		local, err := c.run(ctx, &slash.Call{Platform: "tui", Config: cfg, Argument: "local"})
		if err != nil || !strings.Contains(local, "own line") || strings.Contains(local, "every profile line") {
			t.Errorf("/debug local on a connection held to one profile = %q, %v, want the profile log alone", local, err)
		}
	})
	full, err := c.run(context.Background(), &slash.Call{Platform: "tui", Config: cfg, SessionID: "every", Argument: "full"})
	if err != nil || !strings.Contains(full, "Profile log") || !strings.Contains(full, "Shared log") {
		t.Errorf("/debug full for a client connected for every profile = %q, %v, want both logs", full, err)
	}
}
