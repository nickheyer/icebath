package sessions

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions/insights"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// insightTools caps how many recent sessions are scanned for tool-call and tool-result breakdowns.
const insightTools = 300

// ListBare lists sessions matching filter without loading message previews.
func ListBare(ctx context.Context, store Store, filter *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error) {
	return store.Bare(ctx, filter)
}

// Called records a single visible tool call from a session transcript.
type Called struct {
	Session, Tool, Arguments string
	At                       time.Time
}

// insighting stores optional callbacks for skill metadata and source display names.
type insighting struct {
	skilled func(cfg *config.Config) (insights.Skills, error)
	named   func() []tools.Place
}

// Skilling registers the callback that provides per-profile skill tool metadata for Insights.
func (s *Sessions) Skilling(skilled func(cfg *config.Config) (insights.Skills, error)) {
	s.insight.skilled = skilled
}

// Naming registers the callback that maps session source identifiers to display titles.
func (s *Sessions) Naming(places func() []tools.Place) {
	s.insight.named = places
}

// SourceTitle returns the title of the source the server runs work from under the name source, such as a chat platform, or "" when no
// such source has that name.
func (s *Sessions) SourceTitle(source string) string {
	if s.insight.named == nil {
		return ""
	}
	for _, place := range s.insight.named() {
		if strings.EqualFold(place.Name, source) {
			return place.Title
		}
	}
	return ""
}

// Insights aggregates usage, cost, tool, skill, and timing statistics for profile sessions started within the last days (optionally filtered by source).
func (s *Sessions) Insights(ctx context.Context, store Store, cfg *config.Config, days int, source string) (insights.Report, error) {
	days, source = max(days, 1), s.placeOf(source)
	// Flush queued usage deltas first so session counters reflect recent writes.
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
	// Load usage rows for all sessions in the window before applying source filtering.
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

// placeOf resolves a source identifier or display title (case-insensitively) to its canonical source name.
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

// recordOf converts a protobuf Session into an insights.Session.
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

// heard stores message-derived tool and role counts gathered for Insights.
type heard struct {
	tools     map[string]int64
	toolsRead int
	calls     []Called
	roles     insights.Roles
	callsRead int
	stored    MessageStats
	results   map[string]int64
}

// listen queries tool calls, tool results, skill calls, and stored message stats for the target sessions.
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

// storedCount dereferences an optional MessageStats counter, returning 0 when nil.
func storedCount(n *int64) int64 {
	if n == nil {
		return 0
	}
	return *n
}
