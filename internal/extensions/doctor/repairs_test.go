package doctor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestRepairsThatChangeWhatRunsAreKeptToWhoeverMayChangeIt verifies that the repairs /doctor fix and DoctorService.Run offer
// to restart an extension's code and to install its update, which /extensions doctor fix keeps to the person at this computer, are
// refused before they touch the extension to a chat sender, to a sender who may not lower a protection (tools.GuardOf) and to a client
// the server holds to CanLower without it (server.Demand), while the person at a client on this computer reaches the extension.
func TestRepairsThatChangeWhatRunsAreKeptToWhoeverMayChangeIt(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	tm := terminal.New(cfg, hooks.New(cfg))
	host := extensions.New(cfg, &tools.Registry{}, &skills.Registry{}, tm, packages.New(cfg), &sessions.Registry{})
	ticketed := servertest.Ticketed(t, cfg)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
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
	settings := cfg.In("default")
	repairs := map[string]func(context.Context) (string, error){
		"Restarting Sample A": restart(settings, host, "sample-a", "Sample A"),
		"Updating Sample A":   update(settings, host, "sample-a", "Sample A"),
	}
	ctx := context.Background()
	const shared = "This session answers everyone in this chat, so a protection cannot be turned off for all of them from here."
	const unproven = "icebath cannot verify that you started this client."
	chat := tools.WithAuthor(ctx, tools.Author{ID: "user-a", Name: "User A"})
	for what, repair := range repairs {
		for who, c := range map[string]struct {
			ctx  context.Context
			says string
		}{
			"a chat sender":                  {chat, what + " modifies what runs in this profile and can only run locally in icebath."},
			"a chat sender in a shared chat": {tools.WithGuard(chat, shared), "can only run locally in icebath"},
			"a client icebath cannot verify": {tools.WithGuard(ctx, unproven), what + " modifies what runs in this profile, so it was not run. " + unproven},
		} {
			if said, err := repair(c.ctx); err == nil || !strings.Contains(err.Error(), c.says) {
				t.Errorf("%s from %s = %q, %v, want it refused saying %q", what, who, said, err, c.says)
			}
		}
		ticketed("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
			if said, err := repair(ctx); connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "does not allow") {
				t.Errorf("%s through a ticket without CanLower = %q, %v, want PermissionDenied", what, said, err)
			}
		})
		if said, err := repair(ctx); err == nil || err.Error() != "Extension sample-a is not installed." {
			t.Errorf("%s at a client on this computer = %q, %v, want it to reach the extension, which is not installed", what, said, err)
		}
	}
}
