package server

import (
	"cmp"
	"context"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/insights"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Sessions of a skill the answer names at most, how many there were said beside
const skillSessions = 10

// Analytics answers what the sessions of the requested profile, or of the profile in use, used when they started after the requested
// moment, or ever when the request leaves it unset: the rows the usage dashboard reads, by day, by model, in total, by model and provider
// from the session counters and from the model call records, and by helper task. The totals count only the sessions with a model when the
// request asks for that
func (s *service) Analytics(ctx context.Context, request *sessionsv1.AnalyticsRequest) (*sessionsv1.AnalyticsResponse, error) {
	// An unset after takes every session, which the zero time does: every stored start comes after it
	var after time.Time
	if moment := request.GetAfter(); moment != nil {
		if moment.CheckValid() != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, "The moment to read the usage after is not a valid time. Send a time between "+
				"the years 1 and 9999, or none to read every session.")
		}
		after = moment.AsTime()
	}
	profile, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	totals, err := store.UsageSummary(ctx, profile, after, request.GetModelRowsOnly())
	if err != nil {
		return nil, failure(err)
	}
	out := &sessionsv1.AnalyticsResponse{Profile: profile, Totals: usageRow(totals)}
	for _, read := range []struct {
		into *[]*sessionsv1.UsageRow
		rows func(ctx context.Context, profile string, after time.Time) ([]sessions.UsageRow, error)
	}{{&out.Daily, store.DailyUsage}, {&out.Models, store.ModelUsage}, {&out.Routes, store.SessionRoutes}, {&out.RouteToolCalls, store.RouteToolCalls},
		{&out.CallRoutes, store.CallRoutes}, {&out.Tasks, store.TaskRoutes}} {
		rows, err := read.rows(ctx, profile, after)
		if err != nil {
			return nil, failure(err)
		}
		*read.into = make([]*sessionsv1.UsageRow, len(rows))
		for i, row := range rows {
			(*read.into)[i] = usageRow(row)
		}
	}
	return out, nil
}

// A row of a usage read as the answer carries it. A nil sum or average leaves its field unset, and so does a zero time of last use
func usageRow(row sessions.UsageRow) *sessionsv1.UsageRow {
	return &sessionsv1.UsageRow{Day: row.Day, Model: row.Model, Provider: row.Provider, Task: row.Task, Input: row.Input, Output: row.Output,
		CacheRead: row.CacheRead, CacheWrite: row.CacheWrite, Reasoning: row.Reasoning, EstimatedCost: row.Estimated, ActualCost: row.Actual,
		Sessions: row.Sessions, ApiCalls: row.Calls, ToolCalls: row.ToolCalls, LastUsed: stamp(row.LastUsed), AverageTokens: row.AverageTokens}
}

// The report as the service answers it, of the profile named
func insighted(profile string, r insights.Report) *sessionsv1.InsightsResponse {
	out := &sessionsv1.InsightsResponse{Days: int32(r.Days), Profile: profile, Source: r.Source, Sessions: r.Sessions, Messages: r.Messages,
		ToolCalls: r.ToolCalls, Input: r.Usage.Input, Output: r.Usage.Output, Cached: r.Usage.CacheRead, CacheWrite: r.Usage.CacheWrite,
		Reasoning: r.Usage.Reasoning, Calls: r.Usage.Calls, Cost: r.Usage.Cost, Actual: r.Usage.Actual, Unpriced: r.Usage.Unpriced,
		Included: r.Usage.Included, UnpricedSessions: r.UnpricedSessions, IncludedSessions: r.IncludedSessions, ActiveDays: int32(r.ActiveDays),
		Streak: int32(r.Streak), ActiveHours: r.Active.Hours(), Finished: r.Finished, Hours: r.Hours, Weekdays: r.Weekdays, ToolsRead: r.ToolsRead,
		SkillsRead: r.CallsRead, UserMessages: r.Roles.User, AssistantMessages: r.Roles.Assistant, ToolMessages: r.Roles.Tool,
		Sources: tallies(r.Sources), Tools: tallies(r.Tools), Directories: tallies(r.Folders), PerDay: tallies(r.PerDay),
		StoredMessages: r.StoredMessages, StoredUserMessages: r.Stored.User, StoredAssistantMessages: r.Stored.Assistant,
		StoredToolMessages: r.Stored.Tool, ToolResults: tallies(r.Results)}
	for _, m := range r.Models {
		out.Models = append(out.Models, &sessionsv1.ModelInsight{Model: m.Model, Provider: m.Provider, Sessions: m.Sessions, Calls: m.Calls,
			Input: m.Input, Output: m.Output, CacheRead: m.CacheRead, CacheWrite: m.CacheWrite, Reasoning: m.Reasoning, Cost: m.Cost,
			Actual: m.Actual, Unpriced: m.Unpriced, Included: m.Included, Tasks: m.Tasks, ToolCalls: m.ToolCalls})
	}
	if r.Longest != nil {
		out.Longest = sessionOf(profile, *r.Longest)
	}
	for _, n := range r.Notable {
		out.Notable = append(out.Notable, &sessionsv1.NotableSession{Kind: n.What, Session: sessionOf(profile, n.Session), Value: n.Value})
	}
	skills := &sessionsv1.SkillsInsight{Loads: r.Skills.Loads, Edits: r.Skills.Edits, Known: int64(r.Skills.Known), Read: r.Skills.Read,
		Step: int32(r.Skills.Step)}
	for _, use := range r.Skills.Used {
		skills.Used = append(skills.Used, &sessionsv1.SkillInsight{Name: use.Name, Category: use.Category, Loads: use.Loads, Edits: use.Edits,
			Share: use.Share, Last: stamp(use.Last), Sessions: use.Sessions[:min(skillSessions, len(use.Sessions))],
			SessionCount: int64(len(use.Sessions)), Trend: use.Trend})
	}
	for _, skill := range r.Skills.Unused {
		skills.Unused = append(skills.Unused, &sessionsv1.UnusedSkill{Name: skill.Name, Category: skill.Category, Last: stamp(skill.Last),
			Uses: skill.Uses})
	}
	out.Skills = skills
	return out
}

// Tallies as the answer carries them
func tallies(in []insights.Tally) []*sessionsv1.Tally {
	out := make([]*sessionsv1.Tally, len(in))
	for i, t := range in {
		out[i] = &sessionsv1.Tally{Name: t.Name, Title: t.Title, Count: t.Count, Messages: t.Messages, Tokens: t.Tokens, ToolCalls: t.ToolCalls,
			Cost: t.Cost, Share: t.Share}
	}
	return out
}

// Time as the answer carries it, unset for none
func stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

// What the answer says of a session insights name, of the profile named
func sessionOf(profile string, s insights.Session) *sessionsv1.Session {
	return &sessionsv1.Session{Id: s.ID, Title: s.Title, Profile: profile, Source: cmp.Or(s.Created, s.Source), Surface: s.Source, Model: s.Model,
		Provider: s.Provider, Directory: s.Folder, Created: stamp(s.Started), Ended: stamp(s.Ended), Messages: s.Messages, ToolCalls: s.ToolCalls,
		Usage: &sessionsv1.Usage{ApiCalls: s.Usage.Calls, Input: s.Usage.Input, Output: s.Usage.Output, CacheRead: s.Usage.CacheRead,
			CacheWrite: s.Usage.CacheWrite, Reasoning: s.Usage.Reasoning, EstimatedCost: s.Usage.Cost, ActualCost: s.Usage.Actual,
			CostStatus: s.Status}}
}
