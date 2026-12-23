package server_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	doctorserver "github.com/lotekrelay/icebath/v2/internal/doctor/server"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsserver "github.com/lotekrelay/icebath/v2/internal/extensions/server"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// kept is the phrase used when a mutating /extensions command is rejected outside a local session.
const kept = "can only run locally in icebath"

// TestExtensionChangesAreKeptToThePersonAtThisComputer verifies that every /extensions command that changes what runs in a profile is
// refused to a chat app sender, to a sender held to a list of commands, to a command sent in someone else's name and to a sender who may
// not lower a protection, that the person at this computer still reaches the change itself, and that listing and switching an
// extension off are refused to nobody.
func TestExtensionChangesAreKeptToThePersonAtThisComputer(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	tm := terminal.New(cfg, hooks.New(cfg))
	host := extensions.New(cfg, &tools.Registry{}, &skills.Registry{}, tm, packages.New(cfg), &sessions.Registry{})
	checks := doctor.New(cfg)
	srv := server.New(cfg)
	verbs := extensionsserver.Register(srv, cfg, host, checks, doctorserver.Register(srv, cfg, checks))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		tm.Close()
		cfg.Close()
	})
	ctx := context.Background()
	chat := extensionsserver.FromSurface(ctx, "chatapp-a", false)
	local := extensionsserver.FromSurface(ctx, "tui", false)
	changes := []string{"install sample-a", "add sample-a", "owner-a/sample-a", "install sample-a yes --anyway", "update sample-a",
		"on sample-a", "remove sample-a",
		"restart sample-a", "pack install /srv/pack-a.yaml yes", "pack remove pack-a", "pack export --to /srv/pack-a.yaml",
		"project allow sample-a", "project on sample-a", "project set sample-a key-a value-a", "signin sample-a:client-a",
		"signout sample-a:client-a", "refresh sample-a:client-a", "doctor fix", "idle sample-a resume task-a"}
	for _, line := range changes {
		if _, err := verbs.Run(chat, cfg, dir, line); err == nil || !strings.Contains(err.Error(), kept) {
			t.Errorf("/extensions %s from a chat app = %v, want it kept to this computer", line, err)
		}
	}
	const guard = "This session answers everyone in this chat."
	refused := map[string]context.Context{
		"a sender held to a list of commands":       extensionsserver.FromSurface(ctx, "tui", true),
		"a command sent in someone else's name":     tools.WithAuthor(local, tools.Author{ID: "user-a", Name: "User A"}),
		"a run a chat sender scheduled, unanswered": extensionsserver.FromSurface(tools.WithAuthor(ctx, tools.Author{ID: "user-a"}), "unattended", true),
	}
	for who, from := range refused {
		if _, err := verbs.Run(from, cfg, dir, "on sample-a"); err == nil || !strings.Contains(err.Error(), kept) {
			t.Errorf("/extensions on from %s = %v, want it kept to this computer", who, err)
		}
	}
	if _, err := verbs.Run(tools.WithGuard(local, guard), cfg, dir, "on sample-a"); err == nil || !strings.Contains(err.Error(), guard) {
		t.Errorf("/extensions on from a sender who may not lower a protection = %v, want the guard's sentence", err)
	}
	// The person at this computer reaches the change itself, which fails only because nothing named sample-a is installed.
	if _, err := verbs.Run(local, cfg, dir, "on sample-a"); err == nil || !strings.Contains(err.Error(), "Extension sample-a not found") {
		t.Errorf("/extensions on at this computer = %v, want it to reach the extension lookup", err)
	}
	if _, err := verbs.Run(ctx, cfg, dir, "on sample-a"); err == nil || !strings.Contains(err.Error(), "Extension sample-a not found") {
		t.Errorf("/extensions on from an untagged local caller = %v, want it to reach the extension lookup", err)
	}
	// Showing the list and switching an extension off lower nothing, so a chat sender under a guard still reaches them.
	guarded := tools.WithGuard(chat, guard)
	if _, err := verbs.Run(guarded, cfg, dir, "list"); err != nil {
		t.Errorf("/extensions list from a guarded chat sender = %v, want the list", err)
	}
	if _, err := verbs.Run(guarded, cfg, dir, "off sample-a"); err == nil || !strings.Contains(err.Error(), "Extension sample-a not found") {
		t.Errorf("/extensions off from a guarded chat sender = %v, want it to reach the extension lookup", err)
	}
	// The other surfaces of icebath's own clients may start a sign-in too.
	for _, surface := range []string{"desktop", "local", "cli"} {
		from := extensionsserver.FromSurface(ctx, surface, false)
		if _, err := verbs.Run(from, cfg, dir, "signin sample-a:client-a"); err == nil ||
			!strings.Contains(err.Error(), "Extension sample-a is not installed") {
			t.Errorf("/extensions signin from %q = %v, want it to reach the extension lookup", surface, err)
		}
	}
}
