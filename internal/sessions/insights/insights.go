// What the sessions of a stretch of days came to: their use and cost by model and provider, by the place they came from and by folder,
// the skills the agent loaded and changed, when the sessions started, and the sessions that stood out. One aggregation over records a
// store read, which reads nothing itself
package insights

import (
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

// Unknown is the empty key that groups the sessions with no model or no place.
// Its cells show nothing.
const Unknown = ""

// How the cost of a session's calls was known, as its record says
const (
	Estimated = "estimated"
	Included  = "included"
	Unpriced  = "unknown"
)

// Kinds of session that stood out
const (
	Longest      = "longest"
	MostMessages = "messages"
	MostTokens   = "tokens"
	MostTools    = "tools"
)

// Most stretches a trend of a skill is cut into: a longer stretch of days puts several days in each
const trendBuckets = 30

// Dollars below which a difference of costs is the rounding of their sums
const negligible = 1e-9

// What one session's record says, as insights read it
type Session struct {
	ID, Title string
	// Place it came from, such as tui, telegram or cron, and the place that made it when it is shown under another
	Source, Created string
	// Model and provider its turns ran on last
	Model, Provider string
	Folder          string
	Started, Ended  time.Time
	// Messages a user sees, and tool calls
	Messages, ToolCalls int64
	// Its totals as its record keeps them: its own turns on every model, the turns of a route of its turns such as the voice mode model,
	// and what it carries of other sessions. A helper model's calls are in their rows alone
	Usage Usage
	// How the cost of its calls was known: estimated, included or unknown. Empty when nothing said
	Status string
}

// Calls and their tokens and cost
type Usage struct {
	Calls, Input, Output, CacheRead, CacheWrite, Reasoning int64
	// Estimated USD of the calls that could be priced, and USD the provider billed where it said
	Cost, Actual float64
	// Calls whose cost could not be known, left out of Cost, and calls a subscription covers
	Unpriced, Included int64
}

// Tokens of every kind a request sends and gets back
func (u Usage) Tokens() int64 {
	return u.Input + u.Output + u.CacheRead + u.CacheWrite
}

// Whether it holds no call and no token: what a session carries of other sessions, such as the cost of the subagents it started, whose
// own sessions count it
func (u Usage) carried() bool {
	return u.Calls == 0 && u.Tokens() == 0 && u.Reasoning == 0
}

// Usage of both together
func (u Usage) add(o Usage) Usage {
	return Usage{Calls: u.Calls + o.Calls, Input: u.Input + o.Input, Output: u.Output + o.Output, CacheRead: u.CacheRead + o.CacheRead,
		CacheWrite: u.CacheWrite + o.CacheWrite, Reasoning: u.Reasoning + o.Reasoning, Cost: u.Cost + o.Cost, Actual: u.Actual + o.Actual,
		Unpriced: u.Unpriced + o.Unpriced, Included: u.Included + o.Included}
}

// What one model took in one session, as the store keeps it by model, provider, address, billing mode and helper task
type Row struct {
	Session, Model, Provider, BaseURL string
	// How the route billed the calls, such as subscription_included. Empty when it is unknown
	Mode string
	// Helper task the calls ran for, such as compression. Empty for the session's own turns
	Task string
	// How the cost of the calls was known and where it came from, as the latest report said. Empty where no report said
	CostStatus, CostSource string
	Usage
}

// One load or change of a skill through the skill tools
type Call struct {
	Session, Skill string
	// A change of the skill rather than a load
	Edit bool
	At   time.Time
}

// Messages by who wrote them
type Roles struct {
	User, Assistant, Tool int64
}

// A skill of the profile, as the skills host knows it
type Skill struct {
	Name, Category string
	// Latest time it was loaded, viewed or changed by any means, zero for never, and how many times in all
	Last time.Time
	Uses int64
}

// What the skills host tells insights of a profile's skills
type Skills struct {
	// Tools whose calls load a skill and change one, each naming the skill by its name argument
	Loads, Edits []string
	// Every skill of the profile
	Known []Skill
}

// What a report is made of
type Input struct {
	// Days of the stretch, today one of them, its first moment and now. Days and hours are those of the location of Now
	Days       int
	Since, Now time.Time
	// Place the sessions counted alone came from, every place when empty
	Source string
	// Sessions of the stretch, of every place. One that started before Since is left out
	Sessions []Session
	// What each model and helper task took in the sessions. Those of sessions left out are left out
	Rows []Row
	// Loads and changes of skills, and the messages by who wrote them, of the sessions counted, and how many sessions they were read from
	Calls     []Call
	Roles     Roles
	CallsRead int64
	// Every message the sessions counted store, rewound and folded ones and those only the model reads among them, in all and by who wrote
	// them, read from as many sessions as Roles
	StoredMessages int64
	Stored         Roles
	// Calls of each tool by name in the sessions they were read from, and how many sessions those are
	Tools     map[string]int64
	ToolsRead int64
	// Tool results by tool name, every one the sessions the tool calls were read from store
	Results map[string]int64
	// Skills of the profile, and whether they were read: none is said to be unused when they were not
	Skills []Skill
	Known  bool
}

// What one name was counted for: sessions, or calls or stored results of a tool, with their messages, tokens, tool calls and cost
type Tally struct {
	Name string
	// What a user calls it, such as Telegram for telegram, where the reader knows. Empty for the name itself
	Title                              string
	Count, Messages, Tokens, ToolCalls int64
	Cost                               float64
	// Share of every count, in percent
	Share float64
}

// What one model of one provider took over the stretch
type Model struct {
	Model, Provider string
	// Sessions it ran calls in
	Sessions int64
	Usage
	// Helper tasks it ran calls for besides the turns of sessions, sorted
	Tasks []string
	// Tool calls of the sessions whose turns it ran last
	ToolCalls int64
}

// A session that stood out: the longest, or the one with the most messages, tokens or tool calls
type Notable struct {
	What    string
	Session Session
	// Seconds the longest ran, the count of any other
	Value float64
}

// What the agent did with one skill over the stretch
type SkillUse struct {
	Name, Category string
	Loads, Edits   int64
	// Share of every load and change of the stretch, in percent
	Share float64
	Last  time.Time
	// Sessions that loaded or changed it, the one that did so latest first
	Sessions []string
	// Loads and changes in each stretch of Step days, oldest first
	Trend []int64
}

// What the agent did with skills over the stretch
type SkillReport struct {
	Loads, Edits int64
	// Skills it loaded or changed, the most first
	Used []SkillUse
	// Skills of the profile nothing loaded or changed in the stretch: those never used first, then by their last use, oldest first
	Unused []Skill
	// Skills the profile has, and whether they were read
	Known int
	Read  bool
	// Days each stretch of a trend holds
	Step int
}

// What the sessions of a stretch came to
type Report struct {
	Days   int
	Source string
	// Sessions counted, their messages a user sees and their tool calls. The messages by who wrote them, and the sessions those and the
	// skills were read from
	Sessions, Messages, ToolCalls int64
	Roles                         Roles
	CallsRead                     int64
	// Every message the sessions counted store, rewound and folded ones and those only the model reads among them, in all and by who wrote
	// them, beside the messages a user sees in Messages and Roles
	StoredMessages int64
	Stored         Roles
	// What every model took, the cost of what could be priced. What sessions carry of other sessions left out
	Usage Usage
	// Sessions with a call whose cost could not be known, and with one a subscription covers
	UnpricedSessions, IncludedSessions int64
	// Days a session started on, and the most of them in a row
	ActiveDays, Streak int
	// Time the sessions that ended ran, in all, and how many those are
	Active   time.Duration
	Finished int64
	Models   []Model
	// Every place sessions of the stretch came from, the source asked for or not, so each is a choice
	Sources []Tally
	Folders []Tally
	// Sessions started on each day of the stretch, oldest first, each named by its date
	PerDay []Tally
	// Sessions started at each hour of the day, and on each day of the week from Sunday
	Hours, Weekdays []int64
	// Calls of each tool, the most first, and the sessions they were read from
	Tools     []Tally
	ToolsRead int64
	// Tool results by tool name as the sessions the tool calls were read from store them, the most first
	Results []Tally
	// Session with the most messages, and the sessions that stood out
	Longest *Session
	Notable []Notable
	Skills  SkillReport
}

// Whether the session came from the place, or was made there and is shown under another. Every session for no place
func Matches(session Session, source string) bool {
	return source == "" || strings.EqualFold(session.Source, source) || session.Created != "" && strings.EqualFold(session.Created, source)
}

// Skill a call of a skill tool names: its name argument, trimmed. Empty for arguments that name none
func SkillOf(arguments string) string {
	var args map[string]any
	if json.Unmarshal([]byte(arguments), &args) != nil {
		return ""
	}
	name, _ := args["name"].(string)
	return strings.TrimSpace(name)
}

// What the sessions of the stretch came to, those of the source asked for alone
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

// Rows of what the session took that are its own, each model and task, and what its record holds beyond the rows it counts under its own
// model; what it carries of other sessions left out. The record counts the rows of its own turns, those of a route of its turns such as
// the voice mode model, and what it carries, and never a helper model's calls, which stay in their rows alone
func owned(session Session, rows []Row) []Row {
	var held Usage
	var own []Row
	for _, row := range rows {
		if row.Task == "" || row.Task == speechconfig.VoiceChat || row.carried() {
			held = held.add(row.Usage)
		}
		if !row.carried() {
			own = append(own, row)
		}
	}
	whole := session.Usage
	rest := Usage{Calls: max(whole.Calls-held.Calls, 0), Input: max(whole.Input-held.Input, 0), Output: max(whole.Output-held.Output, 0),
		CacheRead: max(whole.CacheRead-held.CacheRead, 0), CacheWrite: max(whole.CacheWrite-held.CacheWrite, 0),
		Reasoning: max(whole.Reasoning-held.Reasoning, 0), Cost: beyond(whole.Cost, held.Cost), Actual: beyond(whole.Actual, held.Actual)}
	if rest.carried() && rest.Cost == 0 && rest.Actual == 0 {
		return own
	}
	// What the record holds beyond its rows was priced as the record says: a cost known, a subscription, a price of nothing, otherwise
	// unknown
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

// Dollars a record's total holds beyond what its rows add up to, none for less than the rounding of their sum
func beyond(total, rows float64) float64 {
	if rest := total - rows; rest > negligible {
		return rest
	}
	return 0
}

// Counts the session under the name, with what it took of its own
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

// Tallies most counted first, then by name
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

// Counts of each tool, its calls or the results stored of it, with its share of every count, the most first, then by name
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

// First moment of the day of the time, where it is
func midnight(at time.Time) time.Time {
	year, month, day := at.Date()
	return time.Date(year, month, day, 0, 0, 0, 0, at.Location())
}

// Calendar days from the first date to the second, each a date as it is written, whatever the clocks did between
func apart(from, to time.Time) int {
	a := time.Date(from.Year(), from.Month(), from.Day(), 12, 0, 0, 0, time.UTC)
	b := time.Date(to.Year(), to.Month(), to.Day(), 12, 0, 0, 0, time.UTC)
	return int(b.Sub(a).Hours() / 24)
}

// Most days in a row among the days a session started on, each named by its date. None for no day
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

// Sessions that stood out, each kind once when one has any of it: the longest of those that ended, then those with the most messages, the
// most tokens in and out, and the most tool calls. Of two alike the first listed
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

// What the agent did with skills in the sessions counted: each skill loaded or changed with its trend over the stretch from its first day,
// ranked as alpha ranks them (the most loads and changes, then loads, then changes, then the latest use, then the name from z), and the
// skills of the profile nothing touched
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

// Order of a yes or no, no first
func boolOrder(yes bool) int {
	if yes {
		return 1
	}
	return 0
}
