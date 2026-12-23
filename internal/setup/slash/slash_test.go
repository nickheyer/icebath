package slash

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/setup"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/firstrun"
)

// testSetup returns the settings and the first run of a fresh settings folder, with a test setting registered.
func testSetup(t *testing.T) (*config.Config, *setup.Setup) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
	t.Setenv("HOME", filepath.Join(dir, "home"))
	t.Setenv("ICEBATH_HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: "test", Title: "Test", Settings: []config.Setting{{Key: "test.note", Title: "Test note", Default: ""}}}})
	st := setup.New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return cfg, st
}

// TestTestReportsTheCheckWhenSavingItFails verifies that /setup test tells what the check found even when its result could not be saved.
func TestTestReportsTheCheckWhenSavingItFails(t *testing.T) {
	cfg, st := testSetup(t)
	st.Register(setup.Steps{{
		Step: firstrun.Step{ID: "check", Title: "Check", Order: 10},
		Prove: func(context.Context, *config.Config, setup.Caller) (setup.Proof, error) {
			return setup.Proof{Worked: true, Said: "The model replied."}, nil
		},
	}})
	// A folder where the progress file belongs makes saving the result fail.
	if err := os.MkdirAll(filepath.Join(cfg.ProfileDir(cfg.Profile()), setup.File), 0o700); err != nil {
		t.Fatal(err)
	}
	said, err := commands{setup: st}.answer(context.Background(), &slash.Call{Argument: "test check", Platform: "tui", Config: cfg})
	if err == nil {
		t.Fatalf("/setup test = %q with no error, want the save failure reported", said)
	}
	if !strings.Contains(err.Error(), "The check passed. The model replied.") || !strings.Contains(err.Error(), "setup progress") {
		t.Fatalf("/setup test error = %q, want the check's outcome and the save failure", err)
	}
}

// TestAStepIsOpenedAndTheNextOneNamed verifies that /setup <step> records the step as the one the run returns to and says where it is
// configured, that /setup next names the step after it, that /setup reviewed takes a step with no setting of its own, and that a word
// naming no step lists the steps there are.
func TestAStepIsOpenedAndTheNextOneNamed(t *testing.T) {
	cfg, st := testSetup(t)
	st.Register(setup.Steps{
		{Step: firstrun.Step{ID: "model", Title: "Model", Order: 10, Needed: true, Setting: "test.note", Proves: true,
			About: "Chooses the model new sessions use."},
			Look: func(context.Context, *config.Config, setup.Caller) firstrun.Found {
				return firstrun.Found{Said: "No model set."}
			},
			Prove: func(context.Context, *config.Config, setup.Caller) (setup.Proof, error) {
				return setup.Proof{Worked: true, Said: "The model replied."}, nil
			}},
		{Step: firstrun.Step{ID: "voice", Title: "Voice", Order: 20, Ways: []string{firstrun.Quick}},
			Look: func(context.Context, *config.Config, setup.Caller) firstrun.Found {
				return firstrun.Found{Said: "Voice is off."}
			}},
	})
	c := commands{setup: st}
	run := func(argument string) string {
		t.Helper()
		said, err := c.answer(context.Background(), &slash.Call{Argument: argument, Platform: surface.Unstated, Config: cfg})
		if err != nil {
			t.Fatalf("/setup %s failed: %v", argument, err)
		}
		return said
	}
	opened := run("model")
	if !strings.Contains(opened, "Chooses the model new sessions use.") || !strings.Contains(opened, "/settings test.note") ||
		!strings.Contains(opened, "/setup test model") {
		t.Fatalf("/setup model = %q, want the step, where it is configured and its check", opened)
	}
	if progress, err := st.Progress(cfg); err != nil || progress.At != "model" {
		t.Fatalf("progress after /setup model = %+v, %v, want the run at model", progress, err)
	}
	if next := run("next model"); !strings.Contains(next, "Voice") {
		t.Fatalf("/setup next model = %q, want the voice step", next)
	}
	if reviewed := run("reviewed voice"); !strings.Contains(reviewed, "Marked as reviewed.") {
		t.Fatalf("/setup reviewed voice = %q, want it marked", reviewed)
	}
	if modes := run("modes"); !strings.Contains(modes, firstrun.Import) {
		t.Fatalf("/setup modes = %q, want every mode", modes)
	}
	_, err := c.answer(context.Background(), &slash.Call{Argument: "nothing", Platform: surface.Unstated, Config: cfg})
	if err == nil || !strings.Contains(err.Error(), "The steps are") {
		t.Fatalf("/setup nothing = %v, want the steps listed", err)
	}
}

// TestRewritingSettingsIsKeptToTheUser verifies that /setup reset and /setup blank apply, which SetupService keeps to CanLower, are
// refused with a sentence to a chat app, to a chat sender, to a sender who may not lower a protection and to a connection whose ticket
// does not carry the capability, and that the settings stay as they were.
func TestRewritingSettingsIsKeptToTheUser(t *testing.T) {
	cfg, st := testSetup(t)
	if err := cfg.Set("test.note", "kept"); err != nil {
		t.Fatal(err)
	}
	// The rule is the command's, so the command is run as the registry gives it.
	registry := slash.New()
	Register(registry, st)
	command, _, ok := registry.Command(cfg, "/setup")
	if !ok {
		t.Fatal("/setup is not registered")
	}
	const unproven = "icebath cannot verify that you started this client."
	refusals := []struct {
		name, platform string
		ctx            context.Context
		want           string
	}{
		{"a chat app", "telegram", context.Background(), "so it runs only from an icebath client."},
		{"a chat sender", surface.Unstated, tools.WithAuthor(context.Background(), tools.Author{ID: "chat-user", Name: "Chat user"}),
			"so it runs only from an icebath client."},
		{"a guarded sender", surface.Unstated, tools.WithGuard(context.Background(), unproven), unproven},
	}
	for _, line := range []string{"reset confirm", "blank apply"} {
		for _, r := range refusals {
			said, err := command.Run(r.ctx, &slash.Call{Argument: line, Platform: r.platform, Config: cfg})
			if err == nil || !strings.Contains(err.Error(), r.want) || !strings.Contains(err.Error(), "rewrites this profile's settings") ||
				!strings.HasSuffix(err.Error(), ".") {
				t.Errorf("/setup %s from %s = %q, %v, want a sentence containing %q", line, r.name, said, err, r.want)
			}
		}
	}
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		for _, line := range []string{"reset confirm", "blank apply"} {
			said, err := command.Run(ctx, &slash.Call{Argument: line, Platform: surface.Unstated, Config: cfg})
			if err == nil || !strings.Contains(err.Error(), "does not carry the grant "+server.CanLower) {
				t.Errorf("/setup %s through a ticket without CanLower = %q, %v, want it refused", line, said, err)
			}
		}
	})
	if got := cfg.GetString("test.note"); got != "kept" {
		t.Fatalf("test.note after the refused resets = %q, want it kept", got)
	}
	_, own := cfg.Files()
	copies, err := filepath.Glob(own + ".pre-setup-*")
	if err != nil || len(copies) != 0 {
		t.Fatalf("copies of the settings file after the refused resets = %v, %v, want none", copies, err)
	}
}
