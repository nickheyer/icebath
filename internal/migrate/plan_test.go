package migrate

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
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

// planned registers the program "tool", read from /virtual, whose items meet the profile in each way a plan item can: one that
// conflicts and offers renaming and replacing, a fresh one, a fresh secret, a refused one, one the profile already holds, and one of
// an option that is off by default and brings keys.
func planned(t *testing.T) (*Migrate, *config.Config) {
	t.Helper()
	cfg := testMigrateConfig(t)
	m := New(cfg, nil, nil)
	fits := map[string]Fit{
		"setting/a":    {State: Differs, Held: "a is y", Settles: []Settle{Rename, Replace}},
		"setting/b":    {State: Fresh},
		"setting/s":    {State: Fresh},
		"setting/r":    {State: Refused, Why: "Not allowed here."},
		"setting/same": {State: Same},
		"setting/e":    {State: Fresh},
	}
	m.Register(Landers{{Kind: Setting{}.Kind(), Plan: func(_ context.Context, _ *config.Config, thing Thing) Fit { return fits[thing.Key] },
		Land: func(context.Context, *config.Config, Thing, Settle) (Landed, error) { return Landed{Did: Added}, nil }}})
	m.Register(Sources{{
		Name:    "tool",
		Title:   "Tool",
		Options: []Option{{ID: "settings", Title: "Settings"}, {ID: "extras", Title: "Extras", Off: true, Keys: true}},
		Find:    func(*config.Config) []Place { return []Place{{Path: "/virtual", Label: "virtual"}} },
		Read: func(context.Context, *config.Config, Place, Ask) (Setup, error) {
			var things []Thing
			for _, key := range []string{"a", "b", "s", "r", "same"} {
				things = append(things, Thing{Key: "setting/" + key, Title: "Setting " + key, Option: "settings", Value: Setting{Key: key, Value: key},
					Secret: key == "s"})
			}
			return Setup{Things: append(things, Thing{Key: "setting/e", Title: "Setting e", Option: "extras", Value: Setting{Key: "e"}})}, nil
		},
	}})
	return m, cfg
}

// itemOf returns the item of plan whose key is key.
func itemOf(t *testing.T, plan Plan, key string) Item {
	t.Helper()
	item, ok := plan.Item(key)
	if !ok {
		t.Fatalf("the plan has no item %s", key)
	}
	return item
}

// TestEditsFollowThePlanRules verifies the rules a person's edits of a plan follow: taking a conflicting item gives it the first
// resolution it offers and taking it again leaves it out, settling cycles through keep and the offered resolutions and refuses one the
// item does not offer or an item with no conflict, a refused item and one the profile already holds cannot be taken, taking a secret
// turns keys on, and turning a part on or off drops the choices of its items.
func TestEditsFollowThePlanRules(t *testing.T) {
	m, cfg := planned(t)
	ask := Ask{Source: "tool", Place: "/virtual"}
	plan := func() Plan {
		t.Helper()
		got, err := m.Plan(t.Context(), cfg, ask)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if conflict := itemOf(t, plan(), "setting/a"); conflict.Comes() || conflict.Settle != Keep {
		t.Fatalf("a conflicting item at first = %+v, want it kept out", conflict)
	}
	said, err := ask.Edit(plan(), EditTake, "setting/a", "", "")
	if err != nil || !strings.Contains(said, "importing it under a new name") {
		t.Fatalf("taking a conflicting item = %q, %v", said, err)
	}
	if taken := itemOf(t, plan(), "setting/a"); !taken.Comes() || taken.Settle != Rename {
		t.Fatalf("the conflicting item taken = %+v, want it renamed in", taken)
	}
	if said, err := ask.Take(itemOf(t, plan(), "setting/a")); err != nil || said != "Setting a is left out." ||
		itemOf(t, plan(), "setting/a").Comes() {
		t.Fatalf("taking it again = %q, %v", said, err)
	}
	if _, err := ask.Resolve(itemOf(t, plan(), "setting/a"), ""); err != nil || itemOf(t, plan(), "setting/a").Settle != Replace ||
		!itemOf(t, plan(), "setting/a").Comes() {
		t.Fatalf("settling the next way = %v, item %+v, want it replacing", err, itemOf(t, plan(), "setting/a"))
	}
	if said, err := ask.Resolve(itemOf(t, plan(), "setting/a"), Keep); err != nil || itemOf(t, plan(), "setting/a").Comes() ||
		!strings.Contains(said, "keeps the profile's value") {
		t.Fatalf("settling by keeping = %q, %v", said, err)
	}
	for key, want := range map[string]string{"setting/b": "has no conflict to resolve"} {
		if _, err := ask.Resolve(itemOf(t, plan(), key), ""); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("settling %s = %v, want %q", key, err, want)
		}
	}
	if _, err := ask.Resolve(itemOf(t, plan(), "setting/a"), Merge); err == nil || !strings.Contains(err.Error(), "cannot be settled by merge") {
		t.Errorf("settling by a way the item does not offer = %v", err)
	}
	for key, want := range map[string]string{"setting/r": "Not allowed here.", "setting/same": "already in the profile"} {
		if _, err := ask.Take(itemOf(t, plan(), key)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("taking %s = %v, want %q", key, err, want)
		}
	}
	if _, err := ask.Edit(plan(), EditTake, "setting/none", "", ""); err == nil || !strings.Contains(err.Error(), "no item setting/none") {
		t.Errorf("taking an item the plan does not have = %v", err)
	}
	if secret := itemOf(t, plan(), "setting/s"); secret.Comes() {
		t.Fatalf("a secret without keys = %+v, want it left out", secret)
	}
	if said, err := ask.Take(itemOf(t, plan(), "setting/s")); err != nil || !ask.Keys || !strings.Contains(said, "keys are included now") ||
		!itemOf(t, plan(), "setting/s").Comes() {
		t.Fatalf("taking a secret = %q, %v, keys %v", said, err, ask.Keys)
	}
	if said, err := ask.Edit(plan(), EditPart, "setting/b", "", ""); err != nil || said != "Settings is left out of the import." ||
		!slices.Contains(ask.Without, "settings") || len(ask.Choices) != 0 || itemOf(t, plan(), "setting/s").Comes() {
		t.Fatalf("turning the settings part off = %q, %v, ask %+v", said, err, ask)
	}
	if said, err := ask.Part(Source{Title: "Tool", Options: []Option{{ID: "extras", Title: "Extras", Off: true, Keys: true}}}, "extras",
		nil); err != nil || said != "Extras is part of the import." || !slices.Contains(ask.With, "extras") || !itemOf(t, plan(), "setting/e").Comes() {
		t.Fatalf("turning the extras part on = %q, %v, ask %+v", said, err, ask)
	}
	if _, err := ask.Edit(plan(), EditPart, "", "sessions", ""); err == nil || !strings.Contains(err.Error(), "no option named sessions") {
		t.Errorf("turning an option the source does not have = %v", err)
	}
}

// TestATakenConflictTakesItsFirstResolutionAndASecretNeedsKeys verifies the plan rule every choice follows, a slash command's --take
// included: a conflicting item taken while it keeps the profile's value takes the first resolution it offers, and a secret item taken
// without keys stays out with a note naming --keys.
func TestATakenConflictTakesItsFirstResolutionAndASecretNeedsKeys(t *testing.T) {
	m, cfg := planned(t)
	for _, settle := range []Settle{"", Keep} {
		plan, err := m.Plan(t.Context(), cfg, Ask{Source: "tool", Place: "/virtual", Choices: map[string]Choice{"setting/a": {Take: true, Settle: settle}}})
		if err != nil {
			t.Fatal(err)
		}
		if taken := itemOf(t, plan, "setting/a"); !taken.Comes() || taken.Settle != Rename {
			t.Errorf("a conflicting item taken with settle %q = %+v, want it renamed in", settle, taken)
		}
	}
	plan, err := m.Plan(t.Context(), cfg, Ask{Source: "tool", Place: "/virtual", Choices: map[string]Choice{"setting/s": {Take: true}}})
	if err != nil {
		t.Fatal(err)
	}
	if secret := itemOf(t, plan, "setting/s"); secret.Comes() || !strings.Contains(secret.Thing.Note, "--keys") {
		t.Errorf("a secret taken without keys = %+v, want it left out with a note naming --keys", secret)
	}
	plan, err = m.Plan(t.Context(), cfg, Ask{Source: "tool", Place: "/virtual", Keys: true, Choices: map[string]Choice{"setting/s": {Take: true}}})
	if err != nil {
		t.Fatal(err)
	}
	if secret := itemOf(t, plan, "setting/s"); !secret.Comes() {
		t.Errorf("a secret taken with keys = %+v, want it imported", secret)
	}
}
