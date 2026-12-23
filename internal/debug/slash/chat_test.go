package slash

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/debug"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/status"
)

// twoLogs is a status registrant offering one log inside the profile folder and one in the shared logs folder, each shared whole.
type twoLogs struct{ mine, shared string }

func (twoLogs) Sections(context.Context, status.Ask) []status.Section { return nil }

func (l twoLogs) Logs(*config.Config) []status.Log {
	return []status.Log{{Title: "Profile log", Path: l.mine, Whole: true}, {Title: "Shared log", Path: l.shared, Whole: true}}
}

// TestAChatsFullReportHoldsItsProfilesLogs verifies that /debug full from a chat prepares a report with the logs inside the profile's
// folder alone, as /logs reads only those there, while one of icebath's own clients also gets the shared logs that hold the records
// of every profile.
func TestAChatsFullReportHoldsItsProfilesLogs(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	st := status.New(cfg)
	c := &commands{debug: debug.New(cfg, st), made: map[string]prepared{}}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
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

	ctx := context.Background()
	for platform, wantShared := range map[string]bool{"telegram": false, "slack": false, "tui": true, "cli": true} {
		said, err := c.run(ctx, &slash.Call{Platform: platform, Config: cfg, SessionID: platform, Argument: "full"})
		if err != nil {
			t.Fatalf("/debug full from %s: %v", platform, err)
		}
		if !strings.Contains(said, "Profile log") || strings.Contains(said, "Shared log") != wantShared {
			t.Errorf("/debug full from %s = %q, want the profile log and the shared log %t", platform, said, wantShared)
		}
	}
	local, err := c.run(ctx, &slash.Call{Platform: "tui", Config: cfg, Argument: "local"})
	if err != nil || !strings.Contains(local, "own line") || !strings.Contains(local, "every profile line") {
		t.Errorf("/debug local from one of icebath's own clients = %q, %v, want both logs", local, err)
	}
}
