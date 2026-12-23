// Package insights aggregates session usage, costs, tools, skills, and activity over a date range from pre-fetched store records.
package insights

import (
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

// Unknown is the empty key used to group sessions without a model or source; its table cells render blank.
const Unknown = ""

// Cost status values recorded on sessions.
const (
	Estimated = "estimated"
	Included  = "included"
	Unpriced  = "unknown"
)

// Notable session category keys.
const (
	Longest      = "longest"
	MostMessages = "messages"
	MostTokens   = "tokens"
	MostTools    = "tools"
)

// Maximum buckets in a skill usage trend; longer date ranges combine multiple days per bucket.
const trendBuckets = 30

// Floating-point rounding tolerance in USD for reconciling session totals with row sums.
const negligible = 1e-9

// Session represents a session record used as input to insights aggregation.
type Session struct {
	ID, Title string
	// Source surface (a client kind, a chat platform such as telegram, or a source of work such as cron) and Created origin when
	// counted under another source.
	Source, Created string
	// Model and provider used in the session's latest turns.
	Model, Provider string
	Folder          string
	Started, Ended  time.Time
	// Visible message count and total tool calls.
	Messages, ToolCalls int64
	// Session totals including own turns, routed turns (e.g., voice mode), and child rollups; helper model calls live only in Rows.
	Usage Usage
	// Cost status: estimated, included, unknown, or empty if unreported.
	Status string
}

// Usage tracks API call counts, token counts, and costs.
type Usage struct {
	Calls, Input, Output, CacheRead, CacheWrite, Reasoning int64
	// Estimated USD cost for priced calls and provider-billed USD cost when reported.
	Cost, Actual float64
	// Calls without pricing (excluded from Cost) and calls covered by a subscription.
	Unpriced, Included int64
}

// Tokens returns the total input, output, cache-read, and cache-write tokens.
func (u Usage) Tokens() int64 {
	return u.Input + u.Output + u.CacheRead + u.CacheWrite
}

// carried reports whether u has zero calls and tokens (e.g., costs rolled up from subagent sessions).
func (u Usage) carried() bool {
	return u.Calls == 0 && u.Tokens() == 0 && u.Reasoning == 0
}

// add returns the element-wise sum of u and o.
func (u Usage) add(o Usage) Usage {
	return Usage{Calls: u.Calls + o.Calls, Input: u.Input + o.Input, Output: u.Output + o.Output, CacheRead: u.CacheRead + o.CacheRead,
		CacheWrite: u.CacheWrite + o.CacheWrite, Reasoning: u.Reasoning + o.Reasoning, Cost: u.Cost + o.Cost, Actual: u.Actual + o.Actual,
		Unpriced: u.Unpriced + o.Unpriced, Included: u.Included + o.Included}
}

// Row represents per-model/provider/endpoint/mode/task usage within a single session.
type Row struct {
	Session, Model, Provider, BaseURL string
	// Billing mode (e.g., subscription_included), or empty if unknown.
	Mode string
	// Helper task name (e.g., compression), or empty for primary session turns.
	Task string
	// Latest reported cost status and source, or empty if unreported.
	CostStatus, CostSource string
	Usage
}

// Call records a single skill load or edit via skill tools.
type Call struct {
	Session, Skill string
	// Edit is true for skill modifications rather than loads.
	Edit bool
	At   time.Time
}

// Roles tracks message counts grouped by role.
type Roles struct {
	User, Assistant, Tool int64
}

// Skill describes a known profile skill and its lifetime usage.
type Skill struct {
	Name, Category string
	// Last is the most recent load/view/edit time (zero if never used); Uses is total invocations.
	Last time.Time
	Uses int64
}

// Skills provides skill tool names and known profile skills to insights.
type Skills struct {
	// Tool names that load or edit skills by their "name" argument.
	Loads, Edits []string
	// All skills configured in the profile.
	Known []Skill
}

// Input tracks the raw session, usage, tool, and skill records aggregated into a Report.
type Input struct {
	// Days in the window (including today), window start (Since), and reference time (Now) determining timezone.
	Days       int
	Since, Now time.Time
	// Optional source filter; empty includes all sources.
	Source string
	// Candidate sessions; sessions starting before Since are excluded.
	Sessions []Session
	// Per-model and helper-task usage rows; rows for excluded sessions are ignored.
	Rows []Row
	// Skill calls, visible message role counts, and number of sessions inspected.
	Calls     []Call
	Roles     Roles
	CallsRead int64
	// Total stored messages (including rewound, compacted, and model-only rows) across the same sessions as Roles.
	StoredMessages int64
	Stored         Roles
	// Tool call counts by tool name and number of sessions inspected.
	Tools     map[string]int64
	ToolsRead int64
	// Stored tool result counts by tool name across the inspected sessions.
	Results map[string]int64
	// Known profile skills; Unused is populated only when Known is true.
	Skills []Skill
	Known  bool
}

// Tally stores aggregated counts and cost for a single source, folder, day, or tool.
type Tally struct {
	Name string
	// Human-readable display title (e.g., "Telegram" for "telegram"), or empty if identical to Name.
	Title                              string
	Count, Messages, Tokens, ToolCalls int64
	Cost                               float64
	// Percentage share of the category total.
	Share float64
}

// Model tracks aggregated usage for a model/provider pair over the date range.
type Model struct {
	Model, Provider string
	// Distinct sessions in which the model ran calls.
	Sessions int64
	Usage
	// Sorted list of helper tasks executed by this model.
	Tasks []string
	// Tool calls from sessions with latest turns on this model.
	ToolCalls int64
}

// Notable identifies a standout session by duration, message count, token count, or tool calls.
type Notable struct {
	What    string
	Session Session
	// Duration in seconds for Longest, or the respective count for other categories.
	Value float64
}

// SkillUse summarizes activity for a single skill over the date range.
type SkillUse struct {
	Name, Category string
	Loads, Edits   int64
	// Percentage share of all skill loads and edits in the window.
	Share float64
	Last  time.Time
	// Session IDs that loaded or edited the skill, most recent first.
	Sessions []string
	// Activity counts per Step-day bucket, oldest first.
	Trend []int64
}

// SkillReport summarizes skill usage and unused profile skills over the date range.
type SkillReport struct {
	Loads, Edits int64
	// Used skills sorted by total activity descending.
	Used []SkillUse
	// Known profile skills unused during the window: never-used first, then oldest-used first.
	Unused []Skill
	// Known skill count and whether profile skills were inspected.
	Known int
	Read  bool
	// Number of days per trend bucket.
	Step int
}

// Report stores the aggregated insights for a date range.
type Report struct {
	Days   int
	Source string
	// Counted sessions, visible messages, tool calls, role breakdown, and inspected session count for Calls.
	Sessions, Messages, ToolCalls int64
	Roles                         Roles
	CallsRead                     int64
	// Total stored messages (including rewound, compacted, and model-only rows) alongside visible Messages and Roles.
	StoredMessages int64
	Stored         Roles
	// Aggregated model usage and cost (excluding rolled-up child costs).
	Usage Usage
	// Sessions containing unpriced calls or subscription-included calls.
	UnpricedSessions, IncludedSessions int64
	// Distinct days with session starts and longest consecutive-day streak.
	ActiveDays, Streak int
	// Total duration and count of completed sessions.
	Active   time.Duration
	Finished int64
	Models   []Model
	// All sources active in the date range (unfiltered by Source) for filter selection.
	Sources []Tally
	Folders []Tally
	// Daily session counts, oldest first, keyed by YYYY-MM-DD.
	PerDay []Tally
	// Session start distributions by hour (0-23) and weekday (Sunday=0..Saturday=6).
	Hours, Weekdays []int64
	// Tool call counts sorted descending, and number of sessions inspected.
	Tools     []Tally
	ToolsRead int64
	// Stored tool result counts sorted descending across the inspected sessions.
	Results []Tally
	// Session with the most messages, and standout sessions by category.
	Longest *Session
	Notable []Notable
	Skills  SkillReport
}

// Matches reports whether session matches source (empty matches all).
func Matches(session Session, source string) bool {
	return source == "" || strings.EqualFold(session.Source, source) || session.Created != "" && strings.EqualFold(session.Created, source)
}

// SkillOf extracts the trimmed "name" argument from a skill tool JSON call, returning "" if invalid or absent.
func SkillOf(arguments string) string {
	var args map[string]any
	if json.Unmarshal([]byte(arguments), &args) != nil {
		return ""
	}
	name, _ := args["name"].(string)
	return strings.TrimSpace(name)
}

// Aggregate computes a Report over in, filtered by in.Source.
func Aggregate(in Input) Report {
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	location := now.Location()
	days := max(in.Days, 1)
	since := in.Since
	if since.IsZero() {
		year, month, day := now.Date()
		since = time.Date(year, month, day, 0, 0, 0, 0, location).AddDate(0, 0, 1-days)
	}
	out := Report{Days: days, Source: in.Source, Roles: in.Roles, CallsRead: in.CallsRead, StoredMessages: in.StoredMessages, Stored: in.Stored,
		Hours: make([]int64, 24), Weekdays: make([]int64, 7), ToolsRead: in.ToolsRead}
	held := map[string][]Row{}
	for _, row := range in.Rows {
		held[row.Session] = append(held[row.Session], row)
	}
	sources, folders, perDay := map[string]*Tally{}, map[string]*Tally{}, map[string]*Tally{}
	models := map[[2]string]*Model{}
	inModel := map[[2]string]map[string]bool{}
	tasks := map[[2]string]map[string]bool{}
	kept, seen := map[string]bool{}, map[string]bool{}
	var counted []Session
	for _, session := range in.Sessions {
		if session.Started.Before(since) || seen[session.ID] {
			continue
		}
		seen[session.ID] = true
		own := owned(session, held[session.ID])
		var spent Usage
		for _, row := range own {
			spent = spent.add(row.Usage)
		}
		count(sources, cmp.Or(session.Source, Unknown), session, spent)
		if !Matches(session, in.Source) {
			continue
		}
		kept[session.ID] = true
		counted = append(counted, session)
		for _, row := range own {
			key := [2]string{cmp.Or(row.Model, Unknown), row.Provider}
			model := models[key]
			if model == nil {
				model = &Model{Model: key[0], Provider: key[1]}
				models[key], inModel[key], tasks[key] = model, map[string]bool{}, map[string]bool{}
			}
			model.Usage = model.Usage.add(row.Usage)
			if !inModel[key][session.ID] {
				inModel[key][session.ID] = true
				model.Sessions++
			}
			if row.Task != "" {
				tasks[key][row.Task] = true
			}
		}
		if spent.Unpriced > 0 {
			out.UnpricedSessions++
		}
		if spent.Included > 0 {
			out.IncludedSessions++
		}
		if session.ToolCalls > 0 {
			key := [2]string{cmp.Or(session.Model, Unknown), session.Provider}
			model := models[key]
			if model == nil {
				model = &Model{Model: key[0], Provider: key[1]}
				models[key], inModel[key], tasks[key] = model, map[string]bool{}, map[string]bool{}
			}
			model.ToolCalls += session.ToolCalls
		}
		out.Sessions++
		out.Messages += session.Messages
		out.ToolCalls += session.ToolCalls
		out.Usage = out.Usage.add(spent)
		if session.Folder != "" {
			count(folders, session.Folder, session, spent)
		}
		started := session.Started.In(location)
		count(perDay, started.Format(time.DateOnly), session, spent)
		out.Hours[started.Hour()]++
		out.Weekdays[started.Weekday()]++
		if !session.Ended.IsZero() && session.Ended.After(session.Started) {
			out.Active += session.Ended.Sub(session.Started)
			out.Finished++
		}
		if out.Longest == nil || session.Messages > out.Longest.Messages {
			longest := session
			out.Longest = &longest
		}
	}
	for key, model := range models {
		model.Tasks = slices.Sorted(maps.Keys(tasks[key]))
		out.Models = append(out.Models, *model)
	}
	slices.SortFunc(out.Models, func(a, b Model) int {
		return cmp.Or(cmp.Compare(b.Tokens(), a.Tokens()), cmp.Compare(b.Sessions, a.Sessions), cmp.Compare(b.Cost, a.Cost),
			cmp.Compare(a.Model, b.Model), cmp.Compare(a.Provider, b.Provider))
	})
	out.ActiveDays, out.Streak = len(perDay), streak(perDay)
	first := midnight(since.In(location))
	for day := first; !day.After(now); day = day.AddDate(0, 0, 1) {
		name := day.Format(time.DateOnly)
		tally := Tally{Name: name}
		if found := perDay[name]; found != nil {
			tally = *found
		}
		out.PerDay = append(out.PerDay, tally)
	}
	out.Sources, out.Folders = ranked(sources), ranked(folders)
	out.Tools = shared(in.Tools)
	out.Results = shared(in.Results)
	out.Notable = notable(counted)
	out.Skills = skilled(in, kept, first, days)
	return out
}

// Owned reports whether row's calls, tokens, and costs are already counted in its session's own totals.
func Owned(row Row) bool {
	return row.Task == "" || row.Task == speechconfig.VoiceChat || row.carried()
}

// owned returns session's non-carried usage rows plus any residual unattributed usage from session.Usage.
// Session totals include primary turns, routed turns (such as voice mode), and carried costs, but not helper model rows.
func owned(session Session, rows []Row) []Row {
	var held Usage
	var own []Row
	for _, row := range rows {
		if Owned(row) {
			held = held.add(row.Usage)
		}
		if !row.carried() {
			own = append(own, row)
		}
	}
	whole := session.Usage
	rest := Usage{Calls: max(whole.Calls-held.Calls, 0), Input: max(whole.Input-held.Input, 0), Output: max(whole.Output-held.Output, 0),
		CacheRead: max(whole.CacheRead-held.CacheRead, 0), CacheWrite: max(whole.CacheWrite-held.CacheWrite, 0),
		Reasoning: max(whole.Reasoning-held.Reasoning, 0), Cost: Beyond(whole.Cost, held.Cost), Actual: Beyond(whole.Actual, held.Actual)}
	if rest.carried() && rest.Cost == 0 && rest.Actual == 0 {
		return own
	}
	// Classify residual usage using the session's cost status.
	switch {
	case rest.Cost > 0 || rest.Actual > 0:
	case session.Status == Included:
		rest.Included = max(rest.Calls, 1)
	case session.Status == Estimated:
	case rest.Calls > 0 || rest.Tokens() > 0 || rest.Reasoning > 0:
		rest.Unpriced = max(rest.Calls, 1)
	}
	return append(own, Row{Session: session.ID, Model: session.Model, Provider: session.Provider, Usage: rest})
}

// Beyond returns total - rows if greater than negligible floating-point rounding noise, or 0 otherwise.
func Beyond(total, rows float64) float64 {
	if rest := total - rows; rest > negligible {
		return rest
	}
	return 0
}

// count accumulates session metrics into tallies[name].
func count(tallies map[string]*Tally, name string, session Session, spent Usage) {
	tally := tallies[name]
	if tally == nil {
		tally = &Tally{Name: name}
		tallies[name] = tally
	}
	tally.Count++
	tally.Messages += session.Messages
	tally.ToolCalls += session.ToolCalls
	tally.Tokens += spent.Tokens()
	tally.Cost += spent.Cost
}

// ranked returns tallies sorted by count descending, then name ascending.
func ranked(tallies map[string]*Tally) []Tally {
	out := make([]Tally, 0, len(tallies))
	for _, tally := range tallies {
		out = append(out, *tally)
	}
	slices.SortFunc(out, func(a, b Tally) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Name, b.Name))
	})
	return out
}

// shared converts name->count into ranked Tallies with percentage shares.
func shared(calls map[string]int64) []Tally {
	var total int64
	tallies := map[string]*Tally{}
	for name, n := range calls {
		total += n
		tallies[name] = &Tally{Name: name, Count: n}
	}
	out := ranked(tallies)
	for i := range out {
		if total > 0 {
			out[i].Share = float64(out[i].Count) / float64(total) * 100
		}
	}
	return out
}

// midnight returns 00:00:00 on the calendar day of at in its location.
func midnight(at time.Time) time.Time {
	year, month, day := at.Date()
	return time.Date(year, month, day, 0, 0, 0, 0, at.Location())
}

// apart returns the number of calendar days between from and to, ignoring DST hour shifts.
func apart(from, to time.Time) int {
	a := time.Date(from.Year(), from.Month(), from.Day(), 12, 0, 0, 0, time.UTC)
	b := time.Date(to.Year(), to.Month(), to.Day(), 12, 0, 0, 0, time.UTC)
	return int(b.Sub(a).Hours() / 24)
}

// streak returns the longest consecutive-day run among YYYY-MM-DD keys in days.
func streak(days map[string]*Tally) int {
	dates := make([]time.Time, 0, len(days))
	for name := range days {
		if at, err := time.Parse(time.DateOnly, name); err == nil {
			dates = append(dates, at)
		}
	}
	slices.SortFunc(dates, func(a, b time.Time) int { return a.Compare(b) })
	best, run := 0, 0
	for i, date := range dates {
		if i > 0 && apart(dates[i-1], date) == 1 {
			run++
		} else {
			run = 1
		}
		best = max(best, run)
	}
	return best
}

// notable selects standout sessions for duration, message count, token count, and tool calls.
func notable(sessions []Session) []Notable {
	var out []Notable
	var longest *Session
	var ran time.Duration
	for i, session := range sessions {
		if session.Ended.IsZero() || !session.Ended.After(session.Started) {
			continue
		}
		if took := session.Ended.Sub(session.Started); longest == nil || took > ran {
			longest, ran = &sessions[i], took
		}
	}
	if longest != nil {
		out = append(out, Notable{What: Longest, Session: *longest, Value: ran.Seconds()})
	}
	for _, kind := range []struct {
		what    string
		measure func(Session) int64
	}{
		{MostMessages, func(s Session) int64 { return s.Messages }},
		{MostTokens, func(s Session) int64 { return s.Usage.Input + s.Usage.Output }},
		{MostTools, func(s Session) int64 { return s.ToolCalls }},
	} {
		var best *Session
		var most int64
		for i, session := range sessions {
			if n := kind.measure(session); best == nil || n > most {
				best, most = &sessions[i], n
			}
		}
		if best != nil && most > 0 {
			out = append(out, Notable{What: kind.what, Session: *best, Value: float64(most)})
		}
	}
	return out
}

// skilled aggregates skill loads, edits, bucketed trends, and unused profile skills for retained sessions.
func skilled(in Input, kept map[string]bool, first time.Time, days int) SkillReport {
	step := (days + trendBuckets - 1) / trendBuckets
	buckets := (days + step - 1) / step
	out := SkillReport{Known: len(in.Skills), Read: in.Known, Step: step}
	categories := map[string]string{}
	for _, skill := range in.Skills {
		categories[skill.Name] = skill.Category
	}
	uses := map[string]*SkillUse{}
	latest := map[string]map[string]time.Time{}
	for _, call := range in.Calls {
		name := strings.TrimSpace(call.Skill)
		if name == "" || !kept[call.Session] {
			continue
		}
		use := uses[name]
		if use == nil {
			use = &SkillUse{Name: name, Category: categories[name], Trend: make([]int64, buckets)}
			uses[name], latest[name] = use, map[string]time.Time{}
		}
		if call.Edit {
			use.Edits++
			out.Edits++
		} else {
			use.Loads++
			out.Loads++
		}
		if call.At.After(use.Last) {
			use.Last = call.At
		}
		if at, seen := latest[name][call.Session]; !seen || call.At.After(at) {
			latest[name][call.Session] = call.At
		}
		if !call.At.IsZero() {
			use.Trend[min(max(apart(first, call.At.In(first.Location()))/step, 0), buckets-1)]++
		}
	}
	actions := out.Loads + out.Edits
	for name, use := range uses {
		for session := range latest[name] {
			use.Sessions = append(use.Sessions, session)
		}
		slices.SortFunc(use.Sessions, func(a, b string) int {
			return cmp.Or(latest[name][b].Compare(latest[name][a]), cmp.Compare(a, b))
		})
		if actions > 0 {
			use.Share = float64(use.Loads+use.Edits) / float64(actions) * 100
		}
		out.Used = append(out.Used, *use)
	}
	slices.SortFunc(out.Used, func(a, b SkillUse) int {
		return cmp.Or(cmp.Compare(b.Loads+b.Edits, a.Loads+a.Edits), cmp.Compare(b.Loads, a.Loads), cmp.Compare(b.Edits, a.Edits),
			b.Last.Compare(a.Last), cmp.Compare(b.Name, a.Name))
	})
	if in.Known {
		for _, skill := range in.Skills {
			if uses[skill.Name] == nil {
				out.Unused = append(out.Unused, skill)
			}
		}
		slices.SortFunc(out.Unused, func(a, b Skill) int {
			return cmp.Or(cmp.Compare(boolOrder(!a.Last.IsZero()), boolOrder(!b.Last.IsZero())), a.Last.Compare(b.Last), cmp.Compare(a.Name, b.Name))
		})
	}
	return out
}

// boolOrder maps false to 0 and true to 1 for sorting.
func boolOrder(yes bool) int {
	if yes {
		return 1
	}
	return 0
}
