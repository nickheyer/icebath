package slash

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	browserserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/browser/server"
	browsertools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/browser/tools"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestBrowserVerbsRunOnTheServer checks that /browser says the agent uses no browser of the user's, lists the places its own browser
// can run, holds connect and close-profile to the rule BrowserService holds them to (a caller that is not a client on the server's
// computer is refused), and answers a verb it does not have with its usage.
func TestBrowserVerbsRunOnTheServer(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(browserconfig.CDPURLEnv, "")
	cfg := config.New(dir)
	host := browser.New(cfg, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	b := browsertools.Register(&tools.Registry{}, &sessions.Registry{}, &profile.Registry{}, cfg, host, nil, nil, nil, nil)
	srv := server.New(cfg)
	c := commands{verbs: browserserver.Register(&srv.Registry, cfg, b, host, srv.Windows)}
	t.Cleanup(func() {
		srv.Close()
		cfg.Close()
	})
	run := func(argument string) (string, error) {
		t.Helper()
		return c.run(t.Context(), &slash.Call{Config: cfg, Argument: argument})
	}
	if said, err := run(""); err != nil || !strings.Contains(said, "The agent uses no browser of yours.") {
		t.Errorf("/browser = (%q, %v), want no browser of the user's", said, err)
	}
	if said, err := run("services"); err != nil || !strings.HasPrefix(said, "**") {
		t.Errorf("/browser services = (%q, %v), want the places grouped", said, err)
	}
	for _, argument := range []string{"connect", "close-profile chrome"} {
		if said, err := run(argument); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("/browser %s from a caller off the server's computer = (%q, %v), want PermissionDenied", argument, said, err)
		}
	}
	if said, err := run("frobnicate now"); err != nil || !strings.Contains(said, "/browser usage:") {
		t.Errorf("/browser frobnicate now = (%q, %v), want the usage", said, err)
	}
}
