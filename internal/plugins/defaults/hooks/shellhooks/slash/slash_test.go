package slash

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	hooksconfig "github.com/nickheyer/icebath/v2/internal/hooks/config"
	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// TestACallerWhoMayNotLowerAProtectionTurnsNoHookSettingOn verifies that /hooks auto-accept and /hooks folders, in every word and letter
// case that turns them on and as a toggle from off, leave the setting off for a caller who may not lower a protection (tools.GuardOf),
// such as a client icebath cannot verify on one of icebath's own surfaces, while turning either off and showing it are refused to
// nobody, and the person at an icebath window turns them on.
func TestACallerWhoMayNotLowerAProtectionTurnsNoHookSettingOn(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("ICEBATH_ACCEPT_HOOKS", "")
	os.Unsetenv("ICEBATH_ACCEPT_HOOKS")
	cfg := config.New(dir)
	hooksconfig.Register(cfg)
	shellconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	settings := cfg.In("default")
	c := commands{}
	ctx := context.Background()
	run := func(ctx context.Context, argument string) (string, error) {
		return c.hooks(ctx, &slash.Call{Platform: "tui", Config: settings, Argument: argument})
	}
	const unproven = "icebath cannot verify that you started this client."
	guarded := tools.WithGuard(ctx, unproven)
	for verb, setting := range map[string]struct {
		key, refusal string
	}{
		"auto-accept": {shellconfig.AutoAccept, "Cannot enable automatic hook approval here."},
		"folders":     {shellconfig.Folders, "Cannot enable hook folders here."},
	} {
		if said, err := run(ctx, verb+" off"); err != nil || settings.GetBool(setting.key) {
			t.Fatalf("/hooks %s off at an icebath window = %q, %v, %s %v", verb, said, err, setting.key, settings.GetBool(setting.key))
		}
		words := []string{verb + " on", strings.ToUpper(verb) + " ON", verb + " yes", verb + " true", verb + " toggle", verb}
		if verb == "auto-accept" {
			words = append(words, "auto_accept on")
		}
		for _, argument := range words {
			said, err := run(guarded, argument)
			if err == nil || !strings.Contains(err.Error(), setting.refusal) || !strings.Contains(err.Error(), unproven) {
				t.Errorf("/hooks %s from a client icebath cannot verify = %q, %v, want it refused with the guard", argument, said, err)
			}
			if settings.GetBool(setting.key) {
				t.Fatalf("/hooks %s from a client icebath cannot verify turned %s on", argument, setting.key)
			}
		}
		for _, argument := range []string{verb + " status", verb + " show", verb + " off"} {
			if said, err := run(guarded, argument); err != nil || settings.GetBool(setting.key) {
				t.Errorf("/hooks %s from a client icebath cannot verify = %q, %v, %s %v, want it answered and left off", argument, said,
					err, setting.key, settings.GetBool(setting.key))
			}
		}
		if said, err := run(ctx, verb+" on"); err != nil || !settings.GetBool(setting.key) {
			t.Errorf("/hooks %s on at an icebath window = %q, %v, %s %v, want it on", verb, said, err, setting.key, settings.GetBool(setting.key))
		}
		if said, err := run(guarded, verb+" off"); err != nil || settings.GetBool(setting.key) {
			t.Errorf("/hooks %s off from a client icebath cannot verify = %q, %v, %s %v, want it off", verb, said, err, setting.key,
				settings.GetBool(setting.key))
		}
	}
}
