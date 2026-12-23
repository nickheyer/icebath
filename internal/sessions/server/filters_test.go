package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// parsed reads values for use as of a fixed moment in UTC, with base as the folder relative folders are read against.
func parsed(use sessionsv1.FilterUse, base string, values map[string]string) *sessionsv1.ParseFilterResponse {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	return parseFilter(nil, &sessionsv1.ParseFilterRequest{Values: values, Use: use, Base: base, Zone: "UTC"}, now)
}

// problemKeys returns the condition keys the problems of response name, in order.
func problemKeys(response *sessionsv1.ParseFilterResponse) []string {
	var keys []string
	for _, problem := range response.GetProblems() {
		keys = append(keys, problem.GetKey())
	}
	return keys
}

// TestParseFilterReadsRangesTimesAndText verifies that counts, amounts, spans of time, dates and text conditions land in the fields of
// the filter they describe, with open ends of a range left unset.
func TestParseFilterReadsRangesTimesAndText(t *testing.T) {
	got := parsed(sessionsv1.FilterUse_FILTER_USE_UNSPECIFIED, "", map[string]string{"messages": "10-200", "tokens": "500+",
		"calls": "-3", "cost": "0.5-2", "idle": "30", "recent": "2026-04-14 08:30", "title": "deploy", "source": "telegram",
		"ended": "compression", "kind": "dm", "archived": "yes"})
	if len(got.GetProblems()) != 0 {
		t.Fatalf("problems = %v, want none", got.GetProblems())
	}
	f := got.GetFilter()
	if f.GetMinMessages() != 10 || f.GetMaxMessages() != 200 || f.GetMinTokens() != 500 || f.MaxTokens != nil || f.MinToolCalls != nil ||
		f.GetMaxToolCalls() != 3 || f.GetMinCost() != 0.5 || f.GetMaxCost() != 2 {
		t.Errorf("ranges = messages %v-%v tokens %v-%v calls %v-%v cost %v-%v", f.MinMessages, f.MaxMessages, f.MinTokens, f.MaxTokens,
			f.MinToolCalls, f.MaxToolCalls, f.MinCost, f.MaxCost)
	}
	if want := time.Date(2026, 5, 16, 12, 0, 0, 0, time.UTC); !f.GetActiveBefore().AsTime().Equal(want) {
		t.Errorf("idle 30 = %v, want %v", f.GetActiveBefore().AsTime(), want)
	}
	// Recent and idle bound the last use from both sides: used after April 14 and untouched since May 16.
	if want := time.Date(2026, 4, 14, 8, 30, 0, 0, time.UTC); !f.GetActiveAfter().AsTime().Equal(want) {
		t.Errorf("recent = %v, want %v", f.GetActiveAfter().AsTime(), want)
	}
	if f.GetTitle() != "deploy" || f.GetSource() != "telegram" || f.GetEndReason() != "compression" || f.GetChatType() != "dm" ||
		!f.GetIncludeArchived() || f.GetIncludePinned() {
		t.Errorf("text and switches = %+v", f)
	}
	if !got.GetNarrowed() {
		t.Error("a filter with text conditions is not narrowed")
	}
	if summary := got.GetSummary(); !strings.Contains(summary, "last used before 2026-05-16 12:00") ||
		!strings.Contains(summary, `from "telegram"`) || !strings.Contains(summary, "with at least 10 messages") {
		t.Errorf("summary = %q", summary)
	}
}

// TestParseFilterReportsEveryProblem verifies that every bad condition is named at once, that the filter is left unset, and that the
// cross-field rules hold.
func TestParseFilterReportsEveryProblem(t *testing.T) {
	got := parsed(sessionsv1.FilterUse_FILTER_USE_UNSPECIFIED, "", map[string]string{"messages": "1.5", "cost": "2-1", "idle": "soon",
		"ended": "exploded", "colour": "red", "pinned": "maybe", "folder": "relative/dir"})
	if got.GetFilter() != nil {
		t.Fatalf("filter = %v, want none with problems", got.GetFilter())
	}
	want := []string{"colour", "ended", "folder", "idle", "messages", "cost", "pinned"}
	if keys := problemKeys(got); !slices.Equal(slices.Sorted(slices.Values(keys)), slices.Sorted(slices.Values(want))) {
		t.Errorf("problem keys = %v, want %v", keys, want)
	}
	for _, problem := range got.GetProblems() {
		if text := problem.GetError(); !strings.HasSuffix(text, ".") || strings.Contains(text, ";") {
			t.Errorf("problem %q is not a whole sentence", text)
		}
	}
	crossed := parsed(sessionsv1.FilterUse_FILTER_USE_UNSPECIFIED, "", map[string]string{"after": "2026-06-10", "before": "2026-06-01",
		"recent": "1", "idle": "2"})
	if keys := problemKeys(crossed); !slices.Equal(keys, []string{"after", "recent"}) {
		t.Errorf("cross-field problem keys = %v, want [after recent]", keys)
	}
	zoned := parseFilter(nil, &sessionsv1.ParseFilterRequest{Values: map[string]string{"after": "2026-06-10"}, Zone: "Mars/Olympus"},
		time.Now())
	if keys := problemKeys(zoned); !slices.Equal(keys, []string{""}) {
		t.Errorf("unknown zone problem keys = %v, want one for the whole filter", keys)
	}
}

// TestParseFilterReadsDatesInTheZoneAsked verifies that a date without a zone is read in the zone the request names.
func TestParseFilterReadsDatesInTheZoneAsked(t *testing.T) {
	got := parseFilter(nil, &sessionsv1.ParseFilterRequest{Values: map[string]string{"after": "2026-06-10 09:00"}, Zone: "Asia/Tokyo"},
		time.Now())
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatalf("LoadLocation(Asia/Tokyo) = %v", err)
	}
	if want := time.Date(2026, 6, 10, 9, 0, 0, 0, tokyo); !got.GetFilter().GetStartedAfter().AsTime().Equal(want) {
		t.Errorf("after = %v, want %v", got.GetFilter().GetStartedAfter().AsTime(), want)
	}
}

// TestParseFilterReadsFoldersAgainstTheBase verifies that a relative folder is read against the base and keeps its trailing separator.
func TestParseFilterReadsFoldersAgainstTheBase(t *testing.T) {
	base := t.TempDir()
	got := parsed(sessionsv1.FilterUse_FILTER_USE_UNSPECIFIED, base, map[string]string{"folder": "src" + string(filepath.Separator)})
	if want := filepath.Join(base, "src") + string(filepath.Separator); got.GetFilter().GetDirectory() != want {
		t.Errorf("folder = %q, want %q", got.GetFilter().GetDirectory(), want)
	}
	absolute := filepath.Join(base, "abs")
	if got := parsed(sessionsv1.FilterUse_FILTER_USE_UNSPECIFIED, "", map[string]string{"folder": absolute}); got.GetFilter().GetDirectory() != absolute {
		t.Errorf("absolute folder = %q, want %q", got.GetFilter().GetDirectory(), absolute)
	}
}

// TestParseFilterFollowsTheRulesOfItsUse verifies the archive narrowing rule, the export widening and the switches each use takes.
func TestParseFilterFollowsTheRulesOfItsUse(t *testing.T) {
	idleOnly := parsed(sessionsv1.FilterUse_FILTER_USE_ARCHIVE, "", map[string]string{"idle": "14"})
	if keys := problemKeys(idleOnly); !slices.Equal(keys, []string{""}) || idleOnly.GetNarrowed() {
		t.Errorf("archive with idle alone: problems %v narrowed %v, want one problem and not narrowed", keys, idleOnly.GetNarrowed())
	}
	running := parsed(sessionsv1.FilterUse_FILTER_USE_ARCHIVE, "", map[string]string{"idle": "14", "source": "cli", "running": "true"})
	if len(running.GetProblems()) != 0 || !running.GetFilter().GetIncludeOwned() {
		t.Errorf("archive with running = %v, %v", running.GetFilter(), running.GetProblems())
	}
	if keys := problemKeys(parsed(sessionsv1.FilterUse_FILTER_USE_ARCHIVE, "", map[string]string{"source": "cli", "pinned": "true"})); !slices.Equal(keys, []string{"pinned"}) {
		t.Errorf("archive with pinned: problem keys %v, want [pinned]", keys)
	}
	exported := parsed(sessionsv1.FilterUse_FILTER_USE_EXPORT, "", map[string]string{"title": "notes"})
	if f := exported.GetFilter(); !f.GetIncludeArchived() || !f.GetIncludePinned() {
		t.Errorf("export with a condition = %+v, want archived and pinned included", f)
	}
	if f := parsed(sessionsv1.FilterUse_FILTER_USE_EXPORT, "", nil).GetFilter(); f.GetIncludeArchived() || f.GetIncludePinned() {
		t.Errorf("export without a condition = %+v, want nothing widened", f)
	}
	deleting := parsed(sessionsv1.FilterUse_FILTER_USE_DELETE, "", map[string]string{"idle": "90", "pinned": "true"})
	if f := deleting.GetFilter(); !f.GetIncludePinned() || f.GetIncludeArchived() {
		t.Errorf("delete with pinned = %+v", f)
	}
}

// TestConditionsStartWithTheTextOfTheirUse verifies the idle text each use starts with, the switches each use lists, and the end reasons
// of the ended choice.
func TestConditionsStartWithTheTextOfTheirUse(t *testing.T) {
	keyed := func(use sessionsv1.FilterUse) map[string]*sessionsv1.Condition {
		out := map[string]*sessionsv1.Condition{}
		for _, condition := range conditions(nil, use) {
			out[condition.GetKey()] = condition
		}
		return out
	}
	deleting := keyed(sessionsv1.FilterUse_FILTER_USE_DELETE)
	if deleting["idle"].GetValue() != "90" || deleting["archived"] == nil || deleting["running"] != nil {
		t.Errorf("delete conditions: idle %q archived %v running %v", deleting["idle"].GetValue(), deleting["archived"], deleting["running"])
	}
	archiving := keyed(sessionsv1.FilterUse_FILTER_USE_ARCHIVE)
	if archiving["idle"].GetValue() != "14" || archiving["running"] == nil || archiving["pinned"] != nil {
		t.Errorf("archive conditions: idle %q running %v pinned %v", archiving["idle"].GetValue(), archiving["running"], archiving["pinned"])
	}
	exporting := keyed(sessionsv1.FilterUse_FILTER_USE_EXPORT)
	if exporting["idle"].GetValue() != "" || exporting["archived"] != nil || exporting["running"] != nil {
		t.Errorf("export conditions: idle %q archived %v running %v", exporting["idle"].GetValue(), exporting["archived"], exporting["running"])
	}
	ended := exporting["ended"]
	if ended.GetKind() != sessionsv1.ConditionKind_CONDITION_KIND_CHOICE || !slices.ContainsFunc(ended.GetChoices(),
		func(choice *sessionsv1.ConditionChoice) bool { return choice.GetValue() == "compression" }) {
		t.Errorf("ended condition = %v", ended)
	}
	if cost := exporting["cost"]; cost.GetKind() != sessionsv1.ConditionKind_CONDITION_KIND_AMOUNT || cost.GetUnit() == "" {
		t.Errorf("cost condition = %v", cost)
	}
}

// TestArchiveRefusesAFilterWithOnlyAnIdleCutoff verifies that Archive refuses a filter with no condition besides its idle cutoff unless
// every is set, and that a narrowed filter passes.
func TestArchiveRefusesAFilterWithOnlyAnIdleCutoff(t *testing.T) {
	store := &archiving{rows: map[string]*sessionsv1.Session{"one": {Id: "one", Profile: "default"}}}
	srv := archiveService(t, store)
	idle := parsed(sessionsv1.FilterUse_FILTER_USE_UNSPECIFIED, "", map[string]string{"idle": "14"}).GetFilter()
	_, err := srv.Archive(t.Context(), &sessionsv1.ArchiveRequest{Filter: idle, DryRun: true})
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "condition besides its idle cutoff") {
		t.Fatalf("Archive with idle alone = %v, want InvalidArgument naming the rule", err)
	}
	if _, err := srv.Archive(t.Context(), &sessionsv1.ArchiveRequest{Filter: idle, DryRun: true, Every: true}); err != nil {
		t.Fatalf("Archive with idle alone and every = %v, want it to run", err)
	}
	if _, err := srv.Archive(t.Context(), &sessionsv1.ArchiveRequest{Filter: &sessionsv1.Filter{Ids: []string{"one"}}, DryRun: true}); err != nil {
		t.Fatalf("Archive of named sessions = %v, want it to run", err)
	}
}

// pruneAsked is an archiving store that remembers the prune requests it ran.
type pruneAsked struct {
	*archiving
	asked []*sessionsv1.PruneRequest
}

func (p *pruneAsked) Stores() map[string]sessions.Store {
	return map[string]sessions.Store{"sqlite": p}
}

func (p *pruneAsked) Prune(ctx context.Context, request *sessionsv1.PruneRequest) (*sessionsv1.PruneResponse, error) {
	p.asked = append(p.asked, request)
	return p.archiving.Prune(ctx, request)
}

// servedBy builds a session service in the default profile backed by the stores of registrant.
func servedBy(t *testing.T, registrant sessions.Registrant) *service {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	host.Register(registrant)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return &service{config: cfg, sessions: host}
}

// TestPruneWithNoConditionKeepsToTheRetention verifies that a prune whose filter sets no condition deletes only the sessions idle longer
// than the profile's retention, that every lifts that, and that a filter with a condition is passed on as it is.
func TestPruneWithNoConditionKeepsToTheRetention(t *testing.T) {
	store := &pruneAsked{archiving: &archiving{rows: map[string]*sessionsv1.Session{"one": {Id: "one", Profile: "default"}}}}
	srv := servedBy(t, store)
	before := time.Now()
	if _, err := srv.Prune(t.Context(), &sessionsv1.PruneRequest{DryRun: true}); err != nil {
		t.Fatal(err)
	}
	cutoff := store.asked[0].GetFilter().GetActiveBefore()
	if cutoff == nil || cutoff.AsTime().After(before.Add(-89*24*time.Hour)) || cutoff.AsTime().Before(before.Add(-91*24*time.Hour)) {
		t.Fatalf("prune with no condition cut off at %v, want about 90 days before %v", cutoff, before)
	}
	if _, err := srv.Prune(t.Context(), &sessionsv1.PruneRequest{DryRun: true, Every: true}); err != nil {
		t.Fatal(err)
	}
	if cutoff := store.asked[1].GetFilter().GetActiveBefore(); cutoff != nil {
		t.Fatalf("prune with every cut off at %v, want no cutoff", cutoff.AsTime())
	}
	if _, err := srv.Prune(t.Context(), &sessionsv1.PruneRequest{DryRun: true, Filter: &sessionsv1.Filter{Title: "scratch"}}); err != nil {
		t.Fatal(err)
	}
	if f := store.asked[2].GetFilter(); f.GetActiveBefore() != nil || f.GetTitle() != "scratch" {
		t.Fatalf("prune with a title condition asked for %+v, want the title alone", f)
	}
}
