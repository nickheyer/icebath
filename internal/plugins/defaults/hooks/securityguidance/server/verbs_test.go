package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	securityguidanceconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/securityguidance/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/securityguidance/guidance"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestASenderWhoMayNotLowerAProtectionDoesNotWeakenSecurityGuidance verifies that each /security-guidance change that weakens it
// (turning it off, turning a pattern off, a response mode that stops less than the current one), in any letter case the command takes,
// is refused to a sender who may not lower a protection (tools.GuardOf) and leaves the settings unchanged, while a change that keeps or
// strengthens it is refused to nobody, and a request from an icebath client weakens it.
func TestASenderWhoMayNotLowerAProtectionDoesNotWeakenSecurityGuidance(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	for _, name := range []string{"SECURITY_GUIDANCE_BLOCK", "SECURITY_GUIDANCE_DISABLE"} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	cfg := config.New(dir)
	securityguidanceconfig.Register(cfg, func() []config.Option { return nil })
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
	v := &Verbs{config: cfg, guidance: guidance.New()}
	settings := cfg.In("default")
	from := From{Profile: "default"}
	ctx := context.Background()
	const rule = "child_process_exec"
	if _, err := v.Run(ctx, from, "mode block"); err != nil {
		t.Fatal(err)
	}
	state := func() (bool, string, []string) {
		return settings.GetBool(securityguidanceconfig.Enabled), settings.GetString(securityguidanceconfig.Mode),
			settings.GetStringSlice(securityguidanceconfig.RulesOff)
	}
	const why = "This session answers everyone in this chat, so a protection cannot be turned off for all of them from here."
	guarded := tools.WithGuard(tools.WithAuthor(ctx, tools.Author{ID: "user-a", Name: "User A"}), why)
	for _, line := range []string{"off", "OFF", "rule " + rule + " off", "mode warn", "mode first", "MODE First"} {
		said, err := v.Run(guarded, from, line)
		if err == nil || err.Error() != why {
			t.Errorf("/security-guidance %s from a sender who may not lower a protection = %q, %v, want it refused with the guard", line,
				said, err)
		}
		if on, mode, off := state(); !on || mode != guidance.Block || len(off) != 0 {
			t.Fatalf("/security-guidance %s from a sender who may not lower a protection left it on %v, mode %q, rules off %v", line, on,
				mode, off)
		}
	}
	for _, line := range []string{"on", "mode block", "rule " + rule + " on", "status", "rules"} {
		if said, err := v.Run(guarded, from, line); err != nil {
			t.Errorf("/security-guidance %s from a sender who may not lower a protection = %q, %v, want it run", line, said, err)
		}
	}
	if _, err := v.Run(ctx, from, "mode first"); err != nil {
		t.Fatal(err)
	}
	if said, err := v.Run(guarded, from, "mode warn"); err == nil || err.Error() != why {
		t.Errorf("/security-guidance mode warn under mode first from a sender who may not lower a protection = %q, %v, want it refused",
			said, err)
	}
	if said, err := v.Run(guarded, from, "mode block"); err != nil || settings.GetString(securityguidanceconfig.Mode) != guidance.Block {
		t.Errorf("/security-guidance mode block under mode first from a sender who may not lower a protection = %q, %v, want it run", said,
			err)
	}
	for _, line := range []string{"rule " + rule + " off", "mode warn", "off"} {
		if said, err := v.Run(ctx, from, line); err != nil {
			t.Errorf("/security-guidance %s at an icebath client = %q, %v, want it run", line, said, err)
		}
	}
	if on, mode, off := state(); on || mode != guidance.Warn || !slices.Equal(off, []string{rule}) {
		t.Errorf("after the client's changes guidance is on %v, mode %q, rules off %v, want off, warn, [%s]", on, mode, off, rule)
	}
}
