package insights

import (
	"math"
	"slices"
	"testing"
	"time"

	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

// now is the fixed reference timestamp used across insights tests.
var now = time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)

const day = 24 * time.Hour

// ran constructs a completed Session starting ago before now.
func ran(id, source, model string, ago, length time.Duration, in, out int64) Session {
	started := now.Add(-ago)
	return Session{ID: id, Source: source, Model: model, Started: started, Ended: started.Add(length),
		Usage: Usage{Calls: 1, Input: in, Output: out}}
}

// stretch constructs an Input covering the last days up to now.
func stretch(days int, source string, sessions []Session, rows []Row, calls []Call) Input {
	since := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1-days)
	return Input{Days: days, Since: since, Now: now, Source: source, Sessions: sessions, Rows: rows, Calls: calls}
}

// populated returns four sessions within 30 days and one 45 days old, ordered newest first.
func populated() ([]Session, []Call) {
	s1 := ran("s1", "cli", "vendor/model-a", 2*day, time.Hour, 50000, 15000)
	s1.Messages, s1.ToolCalls = 11, 4
	s2 := ran("s2", "telegram", "model-b", 5*day, 30*time.Minute, 20000, 8000)
	s2.Messages, s2.ToolCalls = 4, 1
	s3 := ran("s3", "cli", "model-c", 10*day, 2*time.Hour, 100000, 40000)
	s3.Messages, s3.ToolCalls = 8, 4
	s4 := ran("s4", "discord", "vendor/model-a", day, 15*time.Minute, 10000, 5000)
	s4.Messages, s4.ToolCalls = 3, 2
	old := ran("s_old", "cli", "model-d", 45*day, 10*time.Minute, 5000, 2000)
	calls := []Call{
		{Session: "s1", Skill: "github-pr-workflow", At: s1.Started.Add(time.Minute)},
		{Session: "s3", Skill: "systematic-debugging", At: s3.Started.Add(time.Minute)},
		{Session: "s4", Skill: "github-pr-workflow", At: s4.Started.Add(time.Minute)},
		{Session: "s4", Skill: "github-code-review", Edit: true, At: s4.Started.Add(2 * time.Minute)},
	}
	return []Session{s4, s1, s2, s3, old}, calls
}

func models(r Report) map[string]Model {
	out := map[string]Model{}
	for _, m := range r.Models {
		out[m.Model] = m
	}
	return out
}

func near(a, b float64) bool {
	return math.Abs(a-b) < 1e-9
}

func TestTheTotalsOfAStretch(t *testing.T) {
	sessions, calls := populated()
	r := Aggregate(stretch(30, "", sessions, nil, calls))
	if r.Sessions != 4 || r.Usage.Input != 180000 || r.Usage.Output != 68000 || r.Usage.Tokens() != 248000 {
		t.Fatalf("sessions=%d input=%d output=%d; expired session included or total mismatch", r.Sessions, r.Usage.Input, r.Usage.Output)
	}
	if r.Messages != 26 || r.ToolCalls != 11 || r.ActiveDays != 4 || r.Streak != 2 {
		t.Fatalf("messages=%d toolCalls=%d activeDays=%d streak=%d", r.Messages, r.ToolCalls, r.ActiveDays, r.Streak)
	}
	if r.Active != 3*time.Hour+45*time.Minute {
		t.Fatalf("active = %v", r.Active)
	}
	if len(r.PerDay) != 30 || r.PerDay[29].Name != "2026-11-30" || r.PerDay[28].Count != 1 || r.PerDay[27].Count != 1 {
		t.Fatalf("PerDay = %+v", r.PerDay)
	}
	if r.UnpricedSessions != 4 || r.Usage.Unpriced != 4 || r.Usage.Cost != 0 {
		t.Fatalf("unreported cost should remain unpriced: %+v", r.Usage)
	}
	if r.Longest == nil || r.Longest.ID != "s1" {
		t.Fatalf("longest %+v", r.Longest)
	}
	want := map[string]string{Longest: "s3", MostMessages: "s1", MostTokens: "s3", MostTools: "s1"}
	for _, n := range r.Notable {
		if want[n.What] != n.Session.ID {
			t.Errorf("%s is %s, want %s", n.What, n.Session.ID, want[n.What])
		}
		delete(want, n.What)
	}
	if len(want) > 0 {
		t.Fatalf("no notable session for %v", want)
	}
}

func TestSourcesAreEveryPlaceOfTheStretch(t *testing.T) {
	sessions, calls := populated()
	r := Aggregate(stretch(30, "cli", sessions, nil, calls))
	if r.Sessions != 2 || r.Usage.Input != 150000 {
		t.Fatalf("cli alone: %d sessions, %d tokens in", r.Sessions, r.Usage.Input)
	}
	got := map[string]int64{}
	for _, s := range r.Sources {
		got[s.Name] = s.Count
	}
	if got["cli"] != 2 || got["telegram"] != 1 || got["discord"] != 1 || len(got) != 3 || r.Sources[0].Name != "cli" {
		t.Fatalf("sources %+v", r.Sources)
	}
	var names []string
	for _, use := range r.Skills.Used {
		names = append(names, use.Name)
	}
	if !slices.Contains(names, "github-pr-workflow") || slices.Contains(names, "github-code-review") {
		t.Fatalf("skills of cli %v", names)
	}
}

func TestASourceTakesTheSurfaceThatMadeTheSession(t *testing.T) {
	made := func(id, source, created string) Session {
		s := ran(id, source, "model-a", time.Hour, time.Minute, 1, 1)
		s.Created = created
		return s
	}
	sessions := []Session{made("legacy-cli", "cli", "cli"), made("local-cli", "local", "cli"), made("local-tui", "local", "tui"),
		made("tg", "telegram", "telegram")}
	for source, want := range map[string]int64{"cli": 2, "tui": 1, "telegram": 1, "local": 2, "": 4} {
		if r := Aggregate(stretch(30, source, sessions, nil, nil)); r.Sessions != want {
			t.Errorf("%q: %d sessions, want %d", source, r.Sessions, want)
		}
	}
}

func TestAModelSwitchedMidSession(t *testing.T) {
	sw := ran("sw", "cli", "vendor/model-e", time.Hour, time.Minute, 90000, 12000)
	sw.Usage.Calls = 5
	rows := []Row{
		{Session: "sw", Model: "vendor/model-f", Provider: "provider-f", Usage: Usage{Calls: 2, Input: 40000, Output: 8000}},
		{Session: "sw", Model: "vendor/model-e", Provider: "openrouter", Usage: Usage{Calls: 3, Input: 50000, Output: 4000}},
	}
	r := Aggregate(stretch(30, "", []Session{sw}, rows, nil))
	m := models(r)
	ds, op := m["vendor/model-f"], m["vendor/model-e"]
	if len(r.Models) != 2 || ds.Input != 40000 || ds.Tokens() != 48000 || op.Input != 50000 || op.Calls != 3 || op.Tokens() != 54000 {
		t.Fatalf("models %+v", r.Models)
	}
	if ds.Provider != "provider-f" || op.Provider != "openrouter" || ds.Sessions != 1 || op.Sessions != 1 {
		t.Fatalf("models %+v", r.Models)
	}
}

func TestTheOverviewCostIsThePerModelCost(t *testing.T) {
	s := ran("cost", "cli", "model-b", time.Hour, time.Minute, 30, 0)
	s.Usage = Usage{Calls: 2, Input: 30, Cost: 3.75, Actual: 3.0}
	rows := []Row{
		{Session: "cost", Model: "model-a", Provider: "custom", Usage: Usage{Calls: 1, Input: 10, Cost: 1.25, Actual: 1.0}},
		{Session: "cost", Model: "model-b", Provider: "custom-b", Usage: Usage{Calls: 1, Input: 20, Cost: 2.5, Actual: 2.0}},
	}
	r := Aggregate(stretch(30, "", []Session{s}, rows, nil))
	sum := 0.0
	for _, m := range r.Models {
		sum += m.Cost
	}
	if !near(sum, 3.75) || !near(r.Usage.Cost, 3.75) || !near(r.Usage.Actual, 3.0) || len(r.Models) != 2 {
		t.Fatalf("sum %v, overview %+v", sum, r.Usage)
	}
}

func TestHelperTasksCountUnderTheirOwnModel(t *testing.T) {
	s := ran("s1", "cli", "", time.Hour, time.Minute, 1000, 100)
	rows := []Row{
		{Session: "s1", Model: "main-model", Provider: "anthropic", Usage: Usage{Calls: 1, Input: 1000, Output: 100}},
		{Session: "s1", Model: "model-g", Provider: "openrouter", Task: "compression", Usage: Usage{Calls: 1, Input: 5000, Output: 500}},
	}
	r := Aggregate(stretch(30, "", []Session{s}, rows, nil))
	m := models(r)
	if r.Usage.Input != 6000 || r.Usage.Output != 600 || len(r.Models) != 2 {
		t.Fatalf("overview %+v, models %+v", r.Usage, r.Models)
	}
	if row, ok := m["model-g"]; !ok || !slices.Equal(row.Tasks, []string{"compression"}) {
		t.Fatalf("model-g %+v", row)
	}
	if _, ok := m["main-model"]; !ok {
		t.Fatalf("models %+v", r.Models)
	}
}

// Verify that helper-model rows do not hide unattributed session totals and voice-chat rows are not double-counted.
func TestAHelperRowLeavesTheRecordsRemainder(t *testing.T) {
	s := ran("s1", "cli", "main-model", time.Hour, time.Minute, 1700, 170)
	s.Provider, s.Usage.Calls = "provider-a", 3
	rows := []Row{
		{Session: "s1", Model: "main-model", Provider: "provider-a", Usage: Usage{Calls: 1, Input: 1000, Output: 100}},
		{Session: "s1", Model: "model-v", Provider: "provider-v", Task: speechconfig.VoiceChat, Usage: Usage{Calls: 1, Input: 200,
			Output: 20}},
		{Session: "s1", Model: "model-g", Provider: "provider-g", Task: "compression", Usage: Usage{Calls: 1, Input: 5000, Output: 500}},
	}
	r := Aggregate(stretch(30, "", []Session{s}, rows, nil))
	if r.Usage.Input != 6700 || r.Usage.Output != 670 || r.Usage.Calls != 4 {
		t.Fatalf("usage = %+v; remainder (500 in, 50 out, 1 call) lost or row double-counted", r.Usage)
	}
	if m := models(r); m["main-model"].Input != 1500 || m["model-v"].Input != 200 || m["model-g"].Input != 5000 {
		t.Fatalf("models %+v", r.Models)
	}
}

func TestASessionWithNoModel(t *testing.T) {
	r := Aggregate(stretch(30, "", []Session{ran("s1", "cli", "", time.Hour, time.Minute, 1000, 500)}, nil, nil))
	if len(r.Models) != 1 || r.Models[0].Model != Unknown || r.Models[0].Unpriced != 1 || r.Models[0].Cost != 0 {
		t.Fatalf("models %+v", r.Models)
	}
}

func TestPricedAndUnpricedModelsTogether(t *testing.T) {
	estimated := ran("s1", "cli", "vendor/model-a", time.Hour, time.Minute, 10000, 5000)
	estimated.Usage.Cost, estimated.Status = 0.105, Estimated
	local := ran("s2", "cli", "model-local", time.Hour, time.Minute, 10000, 5000)
	local.Status = Unpriced
	rows := []Row{
		{Session: "s1", Model: estimated.Model, Provider: "anthropic", Usage: Usage{Calls: 1, Input: 10000, Output: 5000, Cost: 0.105}},
		{Session: "s2", Model: local.Model, Provider: "custom", Usage: Usage{Calls: 1, Input: 10000, Output: 5000, Unpriced: 1}},
	}
	r := Aggregate(stretch(30, "", []Session{estimated, local}, rows, nil))
	m := models(r)
	if c := m[estimated.Model]; c.Cost <= 0 || c.Unpriced != 0 {
		t.Fatalf("priced %+v", c)
	}
	if l := m["model-local"]; l.Unpriced != 1 || l.Cost != 0 {
		t.Fatalf("unpriced %+v", l)
	}
	if r.Usage.Unpriced != 1 || r.UnpricedSessions != 1 || !near(r.Usage.Cost, 0.105) {
		t.Fatalf("overview %+v, %d sessions unpriced", r.Usage, r.UnpricedSessions)
	}
}

func TestTheCostBuckets(t *testing.T) {
	est := ran("est", "cli", "model-a", time.Hour, time.Minute, 100, 0)
	est.Usage.Cost, est.Usage.Actual = 1.5, 1.0
	inc := ran("inc", "cli", "model-h", time.Hour, time.Minute, 200, 0)
	rows := []Row{
		{Session: "est", Model: "model-a", Provider: "custom", Usage: Usage{Calls: 1, Input: 100, Cost: 1.5, Actual: 1.0}},
		{Session: "inc", Model: "model-h", Provider: "openai-codex", Usage: Usage{Calls: 1, Input: 200, Included: 1}},
	}
	r := Aggregate(stretch(30, "", []Session{est, inc}, rows, nil))
	if !near(r.Usage.Cost, 1.5) || r.Usage.Included != 1 || r.IncludedSessions != 1 || r.UnpricedSessions != 0 {
		t.Fatalf("overview %+v, %d sessions included", r.Usage, r.IncludedSessions)
	}
}

func TestWhatASessionCarriesOfItsSubagentsIsCountedOnce(t *testing.T) {
	parent := ran("parent", "tui", "model-i", time.Hour, time.Minute, 1000, 200)
	parent.Usage = Usage{Calls: 2, Input: 1000, Output: 200, Cost: 0.8}
	child := ran("child", "subagent", "model-i", time.Hour, time.Minute, 300, 0)
	child.Usage.Cost = 0.3
	rows := []Row{
		{Session: "parent", Model: "model-i", Provider: "anthropic", Usage: Usage{Calls: 2, Input: 1000, Output: 200, Cost: 0.5}},
		{Session: "parent", Task: "subagent", Usage: Usage{Cost: 0.3}},
		{Session: "child", Model: "model-i", Provider: "anthropic", Usage: Usage{Calls: 1, Input: 300, Cost: 0.3}},
	}
	r := Aggregate(stretch(30, "", []Session{parent, child}, rows, nil))
	if !near(r.Usage.Cost, 0.8) || len(r.Models) != 1 || r.Models[0].Sessions != 2 {
		t.Fatalf("overview %+v, models %+v", r.Usage, r.Models)
	}
}

func TestWhatARecordHoldsBeyondItsRows(t *testing.T) {
	priced := ran("imported", "claude-code", "model-j", time.Hour, time.Minute, 500, 50)
	priced.Usage.Cost, priced.Status = 0.2, Estimated
	free := ran("free", "cli", "free-model", time.Hour, time.Minute, 500, 50)
	free.Status = Estimated
	covered := ran("covered", "cli", "model-k", time.Hour, time.Minute, 500, 50)
	covered.Status = Included
	r := Aggregate(stretch(30, "", []Session{priced, free, covered}, nil, nil))
	m := models(r)
	if s := m["model-j"]; !near(s.Cost, 0.2) || s.Unpriced != 0 || s.Calls != 1 {
		t.Fatalf("model-j %+v", s)
	}
	if f := m["free-model"]; f.Unpriced != 0 || f.Cost != 0 {
		t.Fatalf("free model %+v", f)
	}
	if c := m["model-k"]; c.Included != 1 || c.Unpriced != 0 {
		t.Fatalf("covered %+v", c)
	}
}

func TestTheSkillsTheAgentLoadedAndChanged(t *testing.T) {
	sessions, calls := populated()
	s := Aggregate(stretch(30, "", sessions, nil, calls)).Skills
	if len(s.Used) != 3 || s.Loads != 3 || s.Edits != 1 {
		t.Fatalf("skills %+v", s)
	}
	top := s.Used[0]
	if top.Name != "github-pr-workflow" || top.Loads != 2 || top.Edits != 0 || top.Last.IsZero() || !near(top.Share, 50) {
		t.Fatalf("top skill %+v", top)
	}
	if !slices.Equal(top.Sessions, []string{"s4", "s1"}) {
		t.Fatalf("top skill sessions = %v, want [s4 s1] (most recent first)", top.Sessions)
	}
	if s.Used[1].Name != "systematic-debugging" || s.Used[2].Name != "github-code-review" {
		t.Fatalf("ranking %+v", s.Used)
	}
}

func TestTheNameASkillCallGives(t *testing.T) {
	for arguments, want := range map[string]string{
		`{"name":"github-pr-workflow"}`:  "github-pr-workflow",
		`{"name":"  padded  "}`:          "padded",
		`{"path":"/tmp/x"}`:              "",
		`{"name":"   "}`:                 "",
		`{"name":5}`:                     "",
		`not json`:                       "",
		`{"action":"edit","name":"one"}`: "one",
	} {
		if got := SkillOf(arguments); got != want {
			t.Errorf("SkillOf(%s) = %q, want %q", arguments, got, want)
		}
	}
	sessions, _ := populated()
	if s := Aggregate(stretch(30, "", sessions, nil, []Call{{Session: "s1", Skill: " "}})).Skills; len(s.Used) != 0 || s.Loads != 0 {
		t.Fatalf("empty skill call should be ignored: %+v", s)
	}
}

func TestSkillsNotUsedInTheStretch(t *testing.T) {
	sessions, calls := populated()
	in := stretch(30, "", sessions, nil, calls)
	in.Skills = []Skill{{Name: "b", Last: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}, {Name: "a"}, {Name: "github-pr-workflow"},
		{Name: "d", Last: time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)}, {Name: "c"}}
	if s := Aggregate(in).Skills; len(s.Unused) != 0 || s.Read || s.Known != 5 {
		t.Fatalf("Unused should be empty when Known is false: %+v", s.Unused)
	}
	in.Known = true
	var names []string
	for _, skill := range Aggregate(in).Skills.Unused {
		names = append(names, skill.Name)
	}
	if !slices.Equal(names, []string{"a", "c", "d", "b"}) {
		t.Fatalf("unused = %v, want [a c d b] (never-used first, then oldest)", names)
	}
}

func TestTheTrendOfASkill(t *testing.T) {
	first := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -89)
	s := ran("s", "cli", "m", 80*day, time.Minute, 1, 1)
	calls := []Call{{Session: "s", Skill: "x", At: first.Add(time.Hour)}, {Session: "s", Skill: "x", At: first.AddDate(0, 0, 2)},
		{Session: "s", Skill: "x", At: first.AddDate(0, 0, 3)}, {Session: "s", Skill: "x", At: now}}
	r := Aggregate(stretch(90, "", []Session{s}, nil, calls)).Skills
	if r.Step != 3 || len(r.Used) != 1 || len(r.Used[0].Trend) != 30 {
		t.Fatalf("step %d, trend %+v", r.Step, r.Used)
	}
	trend := r.Used[0].Trend
	if trend[0] != 2 || trend[1] != 1 || trend[29] != 1 {
		t.Fatalf("trend %v", trend)
	}
	week := Aggregate(stretch(7, "", []Session{ran("w", "cli", "m", time.Hour, time.Minute, 1, 1)}, nil,
		[]Call{{Session: "w", Skill: "y", At: now}})).Skills
	if week.Step != 1 || len(week.Used[0].Trend) != 7 || week.Used[0].Trend[6] != 1 {
		t.Fatalf("a week %+v", week)
	}
}

func TestTheShareOfEachTool(t *testing.T) {
	in := stretch(30, "", nil, nil, nil)
	in.Tools = map[string]int64{"terminal": 2, "search_files": 2, "read_file": 1, "patch": 1, "web_search": 1}
	r := Aggregate(in)
	total := 0.0
	for _, tool := range r.Tools {
		total += tool.Share
	}
	if len(r.Tools) != 5 || math.Abs(total-100) > 0.1 || r.Tools[0].Name != "search_files" || r.Tools[1].Name != "terminal" {
		t.Fatalf("tools %+v", r.Tools)
	}
}

// Verify that Report propagates StoredMessages, Stored role counts, and ranked tool Results.
func TestAggregateCarriesWhatIsStored(t *testing.T) {
	r := Aggregate(Input{Days: 1, StoredMessages: 11, Stored: Roles{User: 2, Assistant: 5, Tool: 4},
		Results: map[string]int64{"terminal": 3, "read_file": 1}})
	if r.StoredMessages != 11 || r.Stored != (Roles{User: 2, Assistant: 5, Tool: 4}) || len(r.Results) != 2 || r.Results[0].Name != "terminal" ||
		r.Results[0].Count != 3 || r.Results[0].Share != 75 || r.Results[1].Name != "read_file" || r.Results[1].Share != 25 {
		t.Fatalf("report: StoredMessages=%d Stored=%+v Results=%+v", r.StoredMessages, r.Stored, r.Results)
	}
}

func TestLedgerSpendCountsOnlyWithinTheWindow(t *testing.T) {
	inWindow := ran("ledger-recent", "curator", "", 2*day, time.Second, 0, 0)
	inWindow.Usage = Usage{}
	beforeWindow := ran("ledger-old", "curator", "", 10*day, time.Second, 0, 0)
	beforeWindow.Usage = Usage{}
	rows := []Row{
		{Session: "ledger-recent", Model: "model-a", Provider: "provider-a", Task: "curator",
			Usage: Usage{Calls: 2, Input: 1200, Output: 300, Cost: 0.05}},
		{Session: "ledger-old", Model: "model-a", Provider: "provider-a", Task: "curator",
			Usage: Usage{Calls: 5, Input: 9000, Output: 1000, Cost: 0.50}},
	}
	r := Aggregate(stretch(7, "", []Session{inWindow, beforeWindow}, rows, nil))
	if r.Sessions != 1 || r.Usage.Calls != 2 || r.Usage.Input != 1200 || r.Usage.Output != 300 || !near(r.Usage.Cost, 0.05) {
		t.Fatalf("windowed ledger report = sessions=%d usage=%+v, want 1 session with 1200 in, 300 out, 0.05 cost",
			r.Sessions, r.Usage)
	}
}
