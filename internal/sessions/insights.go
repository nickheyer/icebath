package sessions

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/insights"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

const (
	// Sessions read for the tools they called, the newest ones, so a long history stays quick
	insightTools = 300
	// Sessions whose messages are read at once for what insights count, by a store that can't count it itself
	insightReaders = 4
)

// A store that counts the tool calls of sessions itself, reading none of their messages
type ToolCounter interface {
	// How many times each tool was called, by its name, in the messages of the sessions of the ids that the person sees, as Messages reads
	// them for Display: those active and those compaction folded away, none the model alone was sent. Read is how many of the sessions it
	// read, those whose messages could not be read left out of both
	ToolCalls(ctx context.Context, ids []string) (calls map[string]int64, read int, err error)
}

// A store that lists sessions without reading the preview of each, for a caller that shows none of them
type BareLister interface {
	// Sessions the filter matches as List finds them, and whether more do than its limit let through, none carrying its preview
	Bare(ctx context.Context, filter *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error)
}

// Sessions the filter matches as List finds them, and whether more do than its limit let through, for a caller that shows the preview
// of none of them: a store that lists without reading the preview of each is asked that way, any other as ever
func ListBare(ctx context.Context, store Store, filter *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error) {
	if bare, ok := store.(BareLister); ok {
		return bare.Bare(ctx, filter)
	}
	return store.List(ctx, filter)
}

// One call of a tool among the messages a person sees of a session, with its arguments as the model wrote them
type Called struct {
	Session, Tool, Arguments string
	At                       time.Time
}

// A store that reads what insights count of sessions itself, reading as little of their messages as it can
type Tallier interface {
	// What each model and helper task of the sessions of the ids took, as RecordUsage kept it
	Usages(ctx context.Context, ids []string) ([]insights.Row, error)
	// Calls of the tools of the names among the messages of the sessions of the ids that the person sees, as Messages reads them for
	// Display, and those messages by who wrote them
	Calls(ctx context.Context, ids, names []string) ([]Called, insights.Roles, error)
}

// What other hosts hand insights: what the skills host knows of each profile's skills, and what each place sessions come from is called;
// nil until they are handed over
type insighting struct {
	skilled func(cfg *config.Config) (insights.Skills, error)
	named   func() []tools.Place
}

// Hands insights what the skills host knows of the skills of each profile: the tools that load and change one, and every skill with its
// use; the skills are said to be unknown where it answers an error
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
	now := time.Now().Local()
	year, month, day := now.Date()
	since := time.Date(year, month, day, 0, 0, 0, 0, time.Local).AddDate(0, 0, 1-days)
	listed, _, err := ListBare(ctx, store, &sessionsv1.Filter{Profile: cfg.Profile(), IncludeArchived: true, IncludeChildren: true,
		IncludeHidden: true, IncludePinned: true, IncludeOpen: true, StartedAfter: timestamppb.New(since), ByStart: true})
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
	// sessions took; the rest of the sessions counted alone
	if tallier, ok := store.(Tallier); ok {
		if rows, err := tallier.Usages(ctx, every); err == nil {
			in.Rows = rows
		}
	}
	found := listen(ctx, store, counted, append(slices.Clone(known.Loads), known.Edits...))
	in.Tools, in.ToolsRead, in.Roles, in.CallsRead = found.tools, int64(found.toolsRead), found.roles, int64(found.callsRead)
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

// Name of the place a person names by its name or by what it is called, such as telegram for Telegram, in any case; the word itself for a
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
	record := insights.Session{ID: session.GetId(), Title: session.GetTitle(), Source: session.GetSource(), Created: session.GetCreatedSource(),
		Model: session.GetModel(), Provider: session.GetProvider(), Folder: session.GetDirectory(), Started: session.GetCreated().AsTime(),
		Messages: session.GetMessages(), ToolCalls: session.GetToolCalls(), Status: usage.GetCostStatus(),
		Usage: insights.Usage{Calls: usage.GetApiCalls(), Input: usage.GetInput(), Output: usage.GetOutput(), CacheRead: usage.GetCacheRead(),
			CacheWrite: usage.GetCacheWrite(), Reasoning: usage.GetReasoning(), Cost: usage.GetEstimatedCost(), Actual: usage.GetActualCost()}}
	if ended := session.GetEnded(); ended != nil {
		record.Ended = ended.AsTime()
	}
	return record
}

// What insights read of the messages of the sessions counted: the calls of each tool, of the newest sessions; the calls of the skill tools
// and the messages by who wrote them, of every session where the store reads them itself, else of the newest; and of how many sessions each
type heard struct {
	tools     map[string]int64
	toolsRead int
	calls     []Called
	roles     insights.Roles
	callsRead int
}

// Reads what the sessions of the ids hold that insights count, the calls of the tools of the names among it: through the store where it
// counts them itself, else, or when its count failed, from the messages of the newest sessions
func listen(ctx context.Context, store Store, ids, names []string) heard {
	newest := ids[:min(insightTools, len(ids))]
	var out heard
	counted, tallied := false, false
	if counter, ok := store.(ToolCounter); ok {
		if calls, read, err := counter.ToolCalls(ctx, newest); err == nil {
			out.tools, out.toolsRead, counted = calls, read, true
		}
	}
	if tallier, ok := store.(Tallier); ok {
		if calls, roles, err := tallier.Calls(ctx, ids, names); err == nil {
			out.calls, out.roles, out.callsRead, tallied = calls, roles, len(ids), true
		}
	}
	if counted && tallied {
		return out
	}
	read := readMessages(ctx, store, newest, names)
	if !counted {
		out.tools, out.toolsRead = read.tools, read.toolsRead
	}
	if !tallied {
		out.calls, out.roles, out.callsRead = read.calls, read.roles, read.callsRead
	}
	return out
}

// What the messages of the sessions a person sees hold that insights count, the calls of the tools of the names among it, a few sessions
// read side by side, one that can't be read left out
func readMessages(ctx context.Context, store Store, ids, names []string) heard {
	each := make([]*heard, len(ids))
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(len(ids), insightReaders) {
		wg.Go(func() {
			for i := int(next.Add(1)) - 1; i < len(ids); i = int(next.Add(1)) - 1 {
				messages, err := store.Messages(ctx, ids[i], Display)
				if err != nil {
					continue
				}
				one := &heard{tools: map[string]int64{}}
				for _, message := range messages {
					switch message.GetRole() {
					case sessionsv1.Role_ROLE_USER:
						one.roles.User++
					case sessionsv1.Role_ROLE_ASSISTANT:
						one.roles.Assistant++
					case sessionsv1.Role_ROLE_TOOL:
						one.roles.Tool++
					}
					for _, call := range message.GetToolCalls() {
						one.tools[call.GetName()]++
						if slices.Contains(names, call.GetName()) {
							one.calls = append(one.calls, Called{Session: ids[i], Tool: call.GetName(), Arguments: call.GetArguments(),
								At: message.GetTime().AsTime()})
						}
					}
				}
				each[i] = one
			}
		})
	}
	wg.Wait()
	out := heard{tools: map[string]int64{}}
	for _, one := range each {
		if one == nil {
			continue
		}
		out.toolsRead++
		out.callsRead++
		for name, n := range one.tools {
			out.tools[name] += n
		}
		out.calls = append(out.calls, one.calls...)
		out.roles.User += one.roles.User
		out.roles.Assistant += one.roles.Assistant
		out.roles.Tool += one.roles.Tool
	}
	return out
}
