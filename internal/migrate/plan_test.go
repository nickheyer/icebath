package migrate

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// testMigrateConfig returns a loaded configuration in a temporary home with the default profile in use.
func testMigrateConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return cfg
}

// Verify Plan expands Preset into With/Without before Source.Read runs, and BotThings respects Without for BotRun.
func TestPresetExpandsBeforeSourceReadAndBotThingsHonorsWithout(t *testing.T) {
	cfg := testMigrateConfig(t)
	m := New(cfg, nil, nil)

	var seenAsk Ask
	m.Register(Sources{{
		Name:    "bot-source",
		Title:   "Bot Source",
		Options: BotOptions("Bot Source"),
		Presets: []Preset{
			{Name: "safe", Title: "Safe", Options: []string{BotIdentity, BotMemory}},
			{Name: "full", Title: "Full", Options: []string{BotIdentity, BotRoutines, BotRun}},
		},
		Find: func(*config.Config) []Place { return []Place{{Path: "/virtual", Label: "virtual"}} },
		Read: func(_ context.Context, _ *config.Config, _ Place, ask Ask) (Setup, error) {
			seenAsk = ask
			return BotThings("Bot Source", "bots", []Bot{{
				Name:         "helper",
				Instructions: "Stay concise.",
				Routines:     []Routine{{Name: "daily", Instruction: "Summarize logs", Schedule: "0 9 * * *"}},
			}}, ask), nil
		},
	}})

	plan, err := m.Plan(t.Context(), cfg, Ask{Source: "bot-source", Place: "/virtual", Preset: "safe"})
	if err != nil {
		t.Fatalf("Plan(safe) failed: %v", err)
	}
	if !slices.Contains(seenAsk.Without, BotRun) || !slices.Contains(seenAsk.Without, BotRoutines) {
		t.Fatalf("safe preset did not populate seenAsk.Without before Read: %+v", seenAsk)
	}
	for _, item := range plan.Items {
		if job, isJob := item.Thing.Value.(Job); isJob && (!job.Paused || item.Take) {
			t.Fatalf("safe preset produced active or taken routine job: %+v", item)
		}
	}

	// Explicit Without: [BotRun] overrides full preset so routines remain paused.
	planFullPaused, err := m.Plan(t.Context(), cfg, Ask{Source: "bot-source", Place: "/virtual", Preset: "full", Without: []string{BotRun}})
	if err != nil {
		t.Fatalf("Plan(full without BotRun) failed: %v", err)
	}
	foundPaused := false
	for _, item := range planFullPaused.Items {
		if job, isJob := item.Thing.Value.(Job); isJob {
			foundPaused = true
			if !job.Paused {
				t.Fatalf("expected routine job to stay paused when Without includes BotRun: %+v", job)
			}
		}
	}
	if !foundPaused {
		t.Fatal("expected routine job item in full plan")
	}
}
