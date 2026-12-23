package server

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

type blueprintSource struct {
	items []runner.Blueprint
}

func (blueprintSource) Sources() []runner.Source { return nil }

func (b blueprintSource) Blueprints(*config.Config) []runner.Blueprint { return b.items }

// Verify that Catalog puts daily, weekly, email, and sorted custom categories before general, preserving order within each category.
func TestCatalogOrdersCategoriesStably(t *testing.T) {
	cfg := config.New(t.TempDir())
	stores := sessions.New(cfg, nil)
	host := runner.New(cfg, nil, &stores.Registry, nil)
	t.Cleanup(func() {
		host.Close()
		stores.Close()
		cfg.Close()
	})
	host.Register(blueprintSource{items: []runner.Blueprint{
		{Key: "gen-1", Title: "Gen 1", Category: "general"},
		{Key: "custom-z", Title: "Z", Category: "ops"},
		{Key: "email-1", Title: "Email 1", Category: "email"},
		{Key: "empty", Title: "Empty", Category: "  "},
		{Key: "weekly-1", Title: "Weekly 1", Category: "weekly"},
		{Key: "daily-1", Title: "Daily 1", Category: "daily"},
		{Key: "custom-a", Title: "A", Category: "analytics"},
		{Key: "weekly-2", Title: "Weekly 2", Category: "weekly"},
		{Key: "daily-2", Title: "Daily 2", Category: "daily"},
	}})
	s := New(cfg, host, nil, nil)
	got := s.Catalog(cfg)
	var keys, cats []string
	for _, b := range got {
		keys = append(keys, b.Key)
		cats = append(cats, b.Category)
	}
	wantKeys := []string{"daily-1", "daily-2", "weekly-1", "weekly-2", "email-1", "custom-a", "custom-z", "gen-1", "empty"}
	if !slices.Equal(keys, wantKeys) {
		t.Fatalf("Catalog keys = %v, want %v", keys, wantKeys)
	}
	wantCats := []string{"daily", "daily", "weekly", "weekly", "email", "analytics", "ops", "general", "general"}
	if !slices.Equal(cats, wantCats) {
		t.Fatalf("Catalog categories = %v, want %v", cats, wantCats)
	}
}

// Verify that ParseSchedule reads days with a clock time, a cron expression, and a timestamp in the zone of now.
func TestParseScheduleReadsDaysClocksCronAndTimestamps(t *testing.T) {
	now, at := time.Date(2026, 1, 5, 8, 0, 0, 0, time.UTC), time.Date(2026, 2, 3, 14, 0, 0, 0, time.UTC)
	for text, want := range map[string]Schedule{
		"weekdays at 9am":         {Kind: KindCron, Expr: "0 9 * * 1-5", Display: "weekdays at 9am"},
		"monday and friday 17:30": {Kind: KindCron, Expr: "30 17 * * 1,5", Display: "monday and friday 17:30"},
		"0 9 * * *":               {Kind: KindCron, Expr: "0 9 * * *", Display: "0 9 * * *"},
		"2026-02-03T14:00":        {Kind: KindOnce, RunAt: at, Display: "once at 2026-02-03 14:00"},
	} {
		got, err := ParseSchedule(text, now)
		if err != nil {
			t.Errorf("ParseSchedule(%q) failed: %v", text, err)
			continue
		}
		if got.Kind != want.Kind || got.Expr != want.Expr || got.Display != want.Display || !got.RunAt.Equal(want.RunAt) {
			t.Errorf("ParseSchedule(%q) = %+v, want %+v", text, got, want)
		}
	}
}

// Verify that fill turns the time and day slots into cron fields and the prompt, keeps an unknown placeholder, and refuses a time past
// 23:59, and that BlueprintSeed offers every day choice for a day slot.
func TestBlueprintSlotsFillTheScheduleAndSeed(t *testing.T) {
	b := runner.Blueprint{Key: "report", Title: "Report", Schedule: "{minute} {hour} * * {dow}",
		Prompt: "Report at {time} on {recurrence} for {team}.",
		Slots:  []runner.Slot{timeSlot("08:00"), {Name: "recurrence", Kind: runner.SlotDays, Label: "Days", Default: "weekdays"}}}
	for _, c := range []struct {
		given            map[string]string
		schedule, prompt string
	}{
		{map[string]string{}, "0 8 * * 1-5", "Report at 08:00 on weekdays for {team}."},
		{map[string]string{"time": "07:05", "recurrence": "monday"}, "5 7 * * 1", "Report at 07:05 on monday for {team}."},
	} {
		schedule, prompt, err := fill(b, c.given)
		if err != nil || schedule != c.schedule || prompt != c.prompt {
			t.Errorf("fill(%v) = %q, %q, %v, want %q, %q", c.given, schedule, prompt, err, c.schedule, c.prompt)
		}
	}
	if _, _, err := fill(b, map[string]string{"time": "24:00"}); err == nil {
		t.Errorf("fill with the time 24:00 succeeded, want an error")
	}
	want := "- Days (recurrence), one of: everyday, weekdays, weekends, sunday, monday, tuesday, wednesday, thursday, friday, saturday " +
		"[default: weekdays]"
	if seed := BlueprintSeed(b); !strings.Contains(seed, want) {
		t.Errorf("BlueprintSeed is missing the line %q:\n%s", want, seed)
	}
}

// Verify that the triage answer format asks for a list of scores, each with an index, a score, and a reason, and stays the same value.
func TestTriageFormatAsksForAListOfScores(t *testing.T) {
	format := triageFormat()
	if required, _ := format.Schema["required"].([]string); format.Name != "triage_scores" || !slices.Equal(required, []string{"scores"}) {
		t.Fatalf("triage format = %+v, want triage_scores requiring scores", format)
	}
	properties, _ := format.Schema["properties"].(map[string]any)
	scores, _ := properties["scores"].(map[string]any)
	items, _ := scores["items"].(map[string]any)
	if required, _ := items["required"].([]string); !slices.Equal(required, []string{"index", "score", "reason"}) {
		t.Errorf("each score requires %v, want index, score, and reason", required)
	}
	if triageFormat() != format {
		t.Errorf("triageFormat returned another format on its second call")
	}
}
