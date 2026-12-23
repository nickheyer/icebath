package server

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
	"github.com/lotekrelay/icebath/v2/internal/status"
	debugv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/debug/v1"
)

// twoLogs is a status registrant offering one log inside the profile folder and one in the shared logs folder, each shared whole.
type twoLogs struct{ mine, shared string }

func (twoLogs) Sections(context.Context, status.Ask) []status.Section { return nil }

func (l twoLogs) Logs(*config.Config) []status.Log {
	return []status.Log{{Title: "Profile log", Path: l.mine, Whole: true}, {Title: "Shared log", Path: l.shared, Whole: true}}
}

// titles returns the part titles of a collected report, joined.
func titles(response *debugv1.CollectResponse) string {
	var out []string
	for _, part := range response.GetParts() {
		out = append(out, part.GetTitle(), part.GetText())
	}
	return strings.Join(out, "\n")
}

// TestAFullReportForAConnectionHeldToOneProfileHoldsItsOwnLogs verifies that DebugService.Collect with full prepares a report with the
// logs inside the profile's folder alone for a connection held to one profile, whose shared logs hold the records of every profile,
// while a client connected for every profile with the server's password gets the shared logs as well.
func TestAFullReportForAConnectionHeldToOneProfileHoldsItsOwnLogs(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	st := status.New(cfg)
	s := &service{config: cfg, debug: debug.New(cfg, st)}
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
		response, err := s.Collect(ctx, &debugv1.CollectRequest{Profile: "default", Full: true})
		if err != nil {
			t.Errorf("Collect for a connection held to one profile: %v", err)
			return
		}
		if said := titles(response); !strings.Contains(said, "own line") || strings.Contains(said, "every profile line") {
			t.Errorf("Collect for a connection held to one profile = %q, want the profile log alone", said)
		}
	})
	response, err := s.Collect(context.Background(), &debugv1.CollectRequest{Profile: "default", Full: true})
	if err != nil {
		t.Fatal(err)
	}
	if said := titles(response); !strings.Contains(said, "own line") || !strings.Contains(said, "every profile line") {
		t.Errorf("Collect for a client connected for every profile = %q, want both logs", said)
	}
}
