package sessions

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/insights"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Sessions read for the tools they called, the newest ones, so a long history stays quick
const insightTools = 300

// Sessions the filter matches as List finds them, and whether more do than its limit let through, none read for its preview
func ListBare(ctx context.Context, store Store, filter *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error) {
	return store.Bare(ctx, filter)
}

// One call of a tool among the messages a user sees of a session, with its arguments as the model wrote them
type Called struct {
	Session, Tool, Arguments string
	At                       time.Time
}

// What other hosts hand insights: what the skills host knows of each profile's skills, and what each place sessions come from is called;
// nil until they are handed over
type insighting struct {
	skilled func(cfg *config.Config) (insights.Skills, error)
	named   func() []tools.Place
}

// Hands insights what the skills host knows of the skills of each profile: the tools that load and change one, and every skill with its
// use. The skills are said to be unknown where it answers an error
func (s *Sessions) Skilling(skilled func(cfg *config.Config) (insights.Skills, error)) {
	s.insight.skilled = skilled
}

// Hands insights what each place sessions come from is called, such as each chat app, scheduled jobs and the API, the names the Tools screen
// gives them
func (s *Sessions) Naming(places func() []tools.Place) {
	s.insight.named = places
}

// What the sessions of the profile of the settings that started over the last days, today one of them, came to, those of the source alone
// when one is named: their use and cost by model and provider, their places, tools, folders and skills, the days and hours they started
// on, and those that stood out
func (s *Sessions) Insights(ctx context.Context, store Store, cfg *config.Config, days int, source string) (insights.Report, error) {
	days, source = max(days, 1), s.placeOf(source)
	// The usage deltas queued before the report land first, so the counters it reads are exact. A drain that runs out of time reads what is
	// committed
	store.FlushUsage(ctx, UsageFlushWait)
	now := time.Now().Local()
	year, month, day := now.Date()
	since := time.Date(year, month, day, 0, 0, 0, 0, time.Local).AddDate(0, 0, 1-days)
	listed, _, err := ListBare(ctx, store, &sessionsv1.Filter{Profile: cfg.Profile(), IncludeArchived: true, IncludeChildren: true,
		IncludeHidden: true, IncludePinned: true, IncludeOwned: true, StartedAfter: timestamppb.New(since), ByStart: true})
	if err != nil {
		return insights.Report{}, err
	}
	in := insights.Input{Days: days, Since: since, Now: now, Source: source}
	every, counted := make([]string, 0, len(listed)), []string{}
	for _, session := range listed {
		record := recordOf(session)
		in.Sessions = append(in.Sessions, record)
		every = append(every, record.ID)
		if insights.Matches(record, source) {
			counted = append(counted, record.ID)
		}
	}
	var known insights.Skills
	if s.insight.skilled != nil {
		var err error
		known, err = s.insight.skilled(cfg)
		in.Skills, in.Known = known.Known, err == nil
	}
	// What a session took of each model is read for every session of the stretch, so each place it may be filtered to says what its own
	// sessions took. The rest of the sessions counted alone
	if rows, err := store.Usages(ctx, every); err == nil {
		in.Rows = rows
	}
	found := listen(ctx, store, counted, append(slices.Clone(known.Loads), known.Edits...))
	in.Tools, in.ToolsRead, in.Roles, in.CallsRead = found.tools, int64(found.toolsRead), found.roles, int64(found.callsRead)
	in.Results, in.StoredMessages = found.results, found.stored.Total
	in.Stored = insights.Roles{User: storedCount(found.stored.User), Assistant: storedCount(found.stored.Assistant),
		Tool: storedCount(found.stored.Tool)}
	for _, call := range found.calls {
		skill := insights.SkillOf(call.Arguments)
		switch {
		case skill == "":
		case slices.Contains(known.Loads, call.Tool):
			in.Calls = append(in.Calls, insights.Call{Session: call.Session, Skill: skill, At: call.At})
		case slices.Contains(known.Edits, call.Tool):
			in.Calls = append(in.Calls, insights.Call{Session: call.Session, Skill: skill, Edit: true, At: call.At})
		}
	}
	report := insights.Aggregate(in)
	if s.insight.named != nil {
		titles := map[string]string{}
		for _, place := range s.insight.named() {
			titles[place.Name] = place.Title
		}
		for i := range report.Sources {
			report.Sources[i].Title = titles[report.Sources[i].Name]
		}
	}
	return report, nil
}

// Name of the place a user names by its name or by what it is called, such as telegram for Telegram, in any case. The word itself for a
// place of no such name, as a session's source may be one no place lists
func (s *Sessions) placeOf(word string) string {
	word = strings.TrimSpace(word)
	if word == "" || s.insight.named == nil {
		return word
	}
	for _, place := range s.insight.named() {
		if strings.EqualFold(place.Name, word) || strings.EqualFold(place.Title, word) {
			return place.Name
		}
	}
	return word
}

// A session's record as insights read it
func recordOf(session *sessionsv1.Session) insights.Session {
	usage := session.GetUsage()
	record := insights.Session{ID: session.GetId(), Title: session.GetTitle(), Source: cmp.Or(session.GetSurface(), session.GetSource()),
		Created: session.GetSource(),
		Model:   session.GetModel(), Provider: session.GetProvider(), Folder: session.GetDirectory(), Started: session.GetCreated().AsTime(),
		Messages: session.GetMessages(), ToolCalls: session.GetToolCalls(), Status: usage.GetCostStatus(),
		Usage: insights.Usage{Calls: usage.GetApiCalls(), Input: usage.GetInput(), Output: usage.GetOutput(), CacheRead: usage.GetCacheRead(),
			CacheWrite: usage.GetCacheWrite(), Reasoning: usage.GetReasoning(), Cost: usage.GetEstimatedCost(), Actual: usage.GetActualCost()}}
	if ended := session.GetEnded(); ended != nil {
		record.Ended = ended.AsTime()
	}
	return record
}

// What insights read of the messages of the sessions counted: the calls of each tool, of the newest sessions. The calls of the skill tools
// and the messages by who wrote them, of every session. And of how many sessions each. Every message of every session stored, and the
// tool results stored of the newest sessions
type heard struct {
	tools     map[string]int64
	toolsRead int
	calls     []Called
	roles     insights.Roles
	callsRead int
	stored    MessageStats
	results   map[string]int64
}

// Reads what the sessions of the ids hold that insights count, the calls of the tools of the names among it. What the store could not count
// is left empty. What is stored is read only once what is shown of the same sessions was, so both count the sessions the report says
// they were read from
func listen(ctx context.Context, store Store, ids, names []string) heard {
	newest := ids[:min(insightTools, len(ids))]
	out := heard{tools: map[string]int64{}, results: map[string]int64{}}
	if calls, read, err := store.ToolCalls(ctx, newest); err == nil {
		out.tools, out.toolsRead = calls, read
		if results, err := store.ToolResults(ctx, newest); err == nil {
			for _, by := range results {
				for tool, n := range by {
					out.results[tool] += n
				}
			}
		}
	}
	if calls, roles, err := store.Calls(ctx, ids, names); err == nil {
		out.calls, out.roles, out.callsRead = calls, roles, len(ids)
		if stored, err := store.MessageStats(ctx, ids); err == nil {
			out.stored = stored
		}
	}
	return out
}

// A count by role of MessageStats as a number, zero where no message was stored
func storedCount(n *int64) int64 {
	if n == nil {
		return 0
	}
	return *n
}
