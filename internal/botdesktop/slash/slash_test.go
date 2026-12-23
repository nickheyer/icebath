package slash

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/botdesktop"
	botdesktopserver "github.com/lotekrelay/icebath/v2/internal/botdesktop/server"
	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

// desktop returns /desktop over a settings folder the test owns, and the folder's configuration.
func desktop(t *testing.T) (slash.Command, *config.Config) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(config.ManagedDirEnv, filepath.Join(home, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("TERMINAL_ENV", "local")
	cfg := config.New(filepath.Join(home, "icebath"))
	host := terminal.New(cfg, hooks.New(cfg))
	bd := botdesktop.New(cfg, host, browser.New(cfg, packages.New(cfg)))
	srv := server.New(cfg)
	var registry slash.Registry
	Register(&registry, botdesktopserver.Register(srv, cfg, bd))
	t.Cleanup(func() {
		srv.Close()
		bd.Close()
		host.Close()
		cfg.Close()
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	for _, command := range registry.Commands(cfg) {
		if command.Name == "desktop" {
			return command, cfg
		}
	}
	t.Fatal("/desktop is not registered")
	return slash.Command{}, nil
}

// TestDesktopIsAServerCommandForEveryClient verifies /desktop runs on the server for icebath's own clients and chat apps alike, with no
// session, under its one name, and asks a client with a desktop view to open it on what it was given.
func TestDesktopIsAServerCommandForEveryClient(t *testing.T) {
	command, cfg := desktop(t)
	if command.Run == nil || command.LocalOnly || !command.Sessionless || len(command.Aliases) != 0 ||
		command.Usage != botdesktopserver.Usage || command.UiAction == nil || command.UiAction.Target != "desktop" {
		t.Fatalf("/desktop = %+v, want a server command for every client, under one name, that opens the desktop view", command)
	}
	call := &slash.Call{Argument: "status", Config: cfg, Platform: "tui"}
	said, err := command.Run(context.Background(), call)
	if err != nil || !strings.HasPrefix(said, "**Agent desktop**, profile default: ") {
		t.Errorf("/desktop status = %q, %v, want the desktop's state", said, err)
	}
	if call.UiAction == nil || call.UiAction.Kind != slash.UiActionOpenView || call.UiAction.Target != "desktop" ||
		call.UiAction.Argument != "status" {
		t.Errorf("/desktop status asked the client for %+v, want the desktop view on status", call.UiAction)
	}
}

// TestDesktopActsForAWindowAndAProfileTheCallReaches verifies that a chat app, which has no window, cannot take control, and that an
// "@profile" prefix naming a profile that does not exist reads nothing.
func TestDesktopActsForAWindowAndAProfileTheCallReaches(t *testing.T) {
	command, cfg := desktop(t)
	ctx := context.Background()
	if said, err := command.Run(ctx, &slash.Call{Argument: "take", Config: cfg, Platform: "telegram"}); err == nil ||
		!strings.Contains(err.Error(), "came from no window") {
		t.Errorf("/desktop take from a chat app = %q, %v, want it refused for lack of a window", said, err)
	}
	if said, err := command.Run(ctx, &slash.Call{Argument: "@nosuch status", Config: cfg, Platform: "tui"}); err == nil {
		t.Errorf("/desktop @nosuch status = %q, want it refused for a profile that does not exist", said)
	}
}
