package server

import (
	"cmp"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/sessions/insights"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Sessions of a skill the answer names at most, how many there were said beside
const skillSessions = 10

// The report as the service answers it, of the profile named
func insighted(profile string, r insights.Report) *sessionsv1.InsightsResponse {
	out := &sessionsv1.InsightsResponse{Days: int32(r.Days), Profile: profile, Source: r.Source, Sessions: r.Sessions, Messages: r.Messages,
		ToolCalls: r.ToolCalls, Input: r.Usage.Input, Output: r.Usage.Output, Cached: r.Usage.CacheRead, CacheWrite: r.Usage.CacheWrite,
		Reasoning: r.Usage.Reasoning, Calls: r.Usage.Calls, Cost: r.Usage.Cost, Actual: r.Usage.Actual, Unpriced: r.Usage.Unpriced,
		Included: r.Usage.Included, UnpricedSessions: r.UnpricedSessions, IncludedSessions: r.IncludedSessions, ActiveDays: int32(r.ActiveDays),
		Streak: int32(r.Streak), ActiveHours: r.Active.Hours(), Finished: r.Finished, Hours: r.Hours, Weekdays: r.Weekdays, ToolsRead: r.ToolsRead,
		SkillsRead: r.CallsRead, UserMessages: r.Roles.User, AssistantMessages: r.Roles.Assistant, ToolMessages: r.Roles.Tool,
		Sources: tallies(r.Sources), Tools: tallies(r.Tools), Directories: tallies(r.Folders), PerDay: tallies(r.PerDay)}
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
