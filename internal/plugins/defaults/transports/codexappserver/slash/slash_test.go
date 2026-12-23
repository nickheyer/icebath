package slash

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestASenderWhoMayNotLowerAProtectionDoesNotTurnTheCodexAppOn verifies that /codex on, for the profile and for this session only, in any
// letter case, is refused to a sender who may not lower a protection (tools.GuardOf) before anything is switched, while /codex off and
// the person at an icebath window reach the switch itself, which here stops only because the session has no provider yet.
func TestASenderWhoMayNotLowerAProtectionDoesNotTurnTheCodexAppOn(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	c := commands{providers: &provider.Registry{}}
	const noProvider = "This session does not have an active provider yet."
	const why = "This session answers everyone in this chat, so a protection cannot be turned off for all of them from here."
	ctx := context.Background()
	guarded := tools.WithGuard(tools.WithAuthor(ctx, tools.Author{ID: "user-a", Name: "User A"}), why)
	run := func(ctx context.Context, argument string) (string, error) {
		platform := "tui"
		if tools.AuthorOf(ctx) != (tools.Author{}) {
			platform = "chatapp-a"
		}
		return c.run(ctx, &slash.Call{SessionID: "session-a", Platform: platform, Config: cfg.In("default"), Argument: argument})
	}
	for _, argument := range []string{"on", "ON", "on here", "On HERE"} {
		if said, err := run(guarded, argument); err == nil || err.Error() != why {
			t.Errorf("/codex %s from a sender who may not lower a protection = %q, %v, want it refused with the guard", argument, said, err)
		}
		if said, err := run(ctx, argument); err == nil || !strings.Contains(err.Error(), noProvider) {
			t.Errorf("/codex %s at an icebath window = %q, %v, want it to reach the switch", argument, said, err)
		}
	}
	for _, argument := range []string{"off", "off here"} {
		if said, err := run(guarded, argument); err == nil || !strings.Contains(err.Error(), noProvider) {
			t.Errorf("/codex %s from a sender who may not lower a protection = %q, %v, want it to reach the switch", argument, said, err)
		}
	}
}

// TestOnAndOffNameAnyProvider verifies the words /codex on and off take: an optional profile provider, then an optional here.
func TestOnAndOffNameAnyProvider(t *testing.T) {
	for _, c := range []struct {
		words []string
		name  string
		here  bool
		ok    bool
	}{
		{nil, "", false, true},
		{[]string{"here"}, "", true, true},
		{[]string{"HERE"}, "", true, true},
		{[]string{"vendor-a"}, "vendor-a", false, true},
		{[]string{"vendor-a", "here"}, "vendor-a", true, true},
		{[]string{"vendor-a", "vendor-b"}, "", false, false},
		{[]string{"vendor-a", "here", "now"}, "", false, false},
	} {
		name, here, ok := switching(c.words)
		if name != c.name || here != c.here || ok != c.ok {
			t.Errorf("switching(%q) = %q, %v, %v, want %q, %v, %v", c.words, name, here, ok, c.name, c.here, c.ok)
		}
	}
}

// TestCodexVerbsKeepToWhereTheyMayRun verifies that installing Codex is refused in a restricted chat and to a sender who may not lower a
// protection, that sign-in and sign-out are refused to a client on another computer, and that a profile without Codex's own sign-in
// says so for /codex account, all before Codex is asked anything.
func TestCodexVerbsKeepToWhereTheyMayRun(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	c := commands{providers: &provider.Registry{}}
	settings := cfg.In("default")
	ctx := context.Background()
	if _, err := c.run(ctx, &slash.Call{Platform: "chatapp-a", Commands: []string{"codex"}, Config: settings, Argument: "install"}); err == nil ||
		!strings.Contains(err.Error(), "not available in this chat") {
		t.Errorf("/codex install in a restricted chat = %v, want it refused", err)
	}
	const why = "icebath cannot verify that you started this client."
	if _, err := c.run(tools.WithGuard(ctx, why), &slash.Call{Platform: "tui", Config: settings, Argument: "install"}); err == nil ||
		err.Error() != why {
		t.Errorf("/codex install from a guarded sender = %v, want the guard", err)
	}
	for _, argument := range []string{"signin", "signin device", "signout"} {
		if _, err := c.run(ctx, &slash.Call{Platform: "chatapp-a", Config: settings, Argument: argument}); err == nil ||
			!strings.Contains(err.Error(), "from a client on this computer") {
			t.Errorf("/codex %s from another computer = %v, want it refused", argument, err)
		}
	}
	said, err := c.run(ctx, &slash.Call{Platform: "tui", Config: settings, Argument: "account"})
	if err != nil || !strings.Contains(said, "codex_app.signin") {
		t.Errorf("/codex account with the provider account = %q, %v, want the setting that changes it", said, err)
	}
	if said, err := c.run(ctx, &slash.Call{Platform: "tui", Config: settings, Argument: "account now"}); err != nil ||
		!strings.Contains(said, "Unknown /codex command") {
		t.Errorf("/codex account now = %q, %v, want the usage", said, err)
	}
}
