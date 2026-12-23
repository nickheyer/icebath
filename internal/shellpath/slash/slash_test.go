package slash

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/shellpath"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// rig returns /path over a temporary settings folder with the profiles default and work. The home, cache and settings folders are in a
// temporary folder too, so the command never reads or writes the computer's own files. The login shell is sh, so the one startup file
// /path writes is .profile.
func rig(t *testing.T) (commands, *config.Config, *profile.Profiles) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("ZDOTDIR", "")
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("LOCALAPPDATA", filepath.Join(dir, "local"))
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "settings"))
	t.Cleanup(func() { cfg.Close() })
	pr := profile.New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{profile.Default, "work"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}
	sh := shellpath.New(cfg, nil)
	t.Cleanup(func() { sh.Close() })
	return commands{shells: sh}, cfg, pr
}

// TestSettingUpThePathRefusesAConnectionHeldToOneProfileAndAChat verifies that /path setup, with or without --yes, refuses a session on
// a connection held to one profile, as ShellPathService refuses it, and refuses a chat app, before looking at anything, while the bare
// report answers both.
func TestSettingUpThePathRefusesAConnectionHeldToOneProfileAndAChat(t *testing.T) {
	c, cfg, _ := rig(t)
	// The rule is the command's, so the command is run as the registry gives it.
	registry := slash.New()
	registry.Register(c)
	command, _, ok := registry.Command(cfg, "/path")
	if !ok {
		t.Fatal("/path is not registered")
	}
	const scoped = "/path setup writes shell startup files on the server's computer, so it runs only on a connection that reaches " +
		"every profile of this server."
	const chat = "/path setup writes shell startup files on the server's computer, so it runs only from an icebath client."
	// The check runs on the test server's request goroutine, so it reports with Errorf, never Fatal.
	servertest.Ticketed(t, cfg)(profile.Default, server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		for _, line := range []string{"setup", "setup --yes"} {
			if _, err := command.Run(ctx, &slash.Call{Platform: "tui", Config: cfg, Argument: line}); err == nil || err.Error() != scoped {
				t.Errorf("/path %s on a connection held to one profile = %v, want %q", line, err, scoped)
			}
		}
		if said, err := command.Run(ctx, &slash.Call{Platform: "tui", Config: cfg}); err != nil || !strings.HasPrefix(said, "How shells") {
			t.Errorf("/path on a connection held to one profile = %q, %v, want the report", said, err)
		}
	})
	for _, line := range []string{"setup", "setup --yes"} {
		if _, err := command.Run(context.Background(), &slash.Call{Platform: "telegram", Config: cfg, Argument: line}); err == nil ||
			err.Error() != chat {
			t.Errorf("/path %s from a chat app = %v, want %q", line, err, chat)
		}
	}
	if said, err := command.Run(context.Background(), &slash.Call{Platform: "telegram", Config: cfg}); err != nil ||
		!strings.HasPrefix(said, "How shells") {
		t.Errorf("/path from a chat app = %q, %v, want the report", said, err)
	}
}

// TestSettingUpThePathListsThenWritesTheStartupFiles verifies that /path setup lists the startup file that puts the launcher folder on
// PATH and writes nothing, that /path setup --yes writes it, and that the shell path needs no change afterwards.
func TestSettingUpThePathListsThenWritesTheStartupFiles(t *testing.T) {
	if runtime.GOOS == "windows" || proc.Termux() {
		t.Skip("Setting up writes the Windows user PATH or the Termux bin folder, which belong to the computer.")
	}
	c, cfg, pr := rig(t)
	run := func(argument string) string {
		t.Helper()
		said, err := c.run(context.Background(), &slash.Call{Platform: "tui", Config: cfg, Argument: argument})
		if err != nil {
			t.Fatalf("/path %s = %v", argument, err)
		}
		return said
	}
	if said := run("setup"); said != unchanged {
		t.Fatalf("/path setup with no launcher = %q, want %q", said, unchanged)
	}
	if _, err := pr.SetAlias("work", "work-launcher"); err != nil {
		t.Fatal(err)
	}
	rc := filepath.Join(os.Getenv("HOME"), ".profile")
	if said := run(""); !strings.Contains(said, "Run /path setup --yes to write "+rc+".") {
		t.Errorf("/path with the launcher folder off PATH = %q, want it to end by listing %s", said, rc)
	}
	if said := run("setup"); !strings.Contains(said, "\n  "+rc+"\n") || !strings.HasSuffix(said, "Run /path setup --yes to write them.") {
		t.Errorf("/path setup = %q, want it to list %s", said, rc)
	}
	if _, err := os.Stat(rc); !os.IsNotExist(err) {
		t.Fatalf("/path setup without --yes wrote %s: %v", rc, err)
	}
	if said := run("setup --yes"); !strings.Contains(said, "ok Added ") {
		t.Errorf("/path setup --yes = %q, want it to add the launcher folder to %s", said, rc)
	}
	written, err := os.ReadFile(rc)
	if err != nil || !strings.Contains(string(written), "# added by icebath") {
		t.Fatalf("%s after /path setup --yes = %q, %v, want icebath's PATH entry", rc, written, err)
	}
	if said := run("setup"); said != unchanged {
		t.Errorf("/path setup after /path setup --yes = %q, want %q", said, unchanged)
	}
}
