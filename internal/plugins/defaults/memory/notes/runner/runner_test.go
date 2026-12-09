package runner

import (
	"context"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/insights"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/skills/pending"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// on returns a helper call of the review on the route, made under the default profile, with nothing counted yet
func on(model, provider, base string) sessions.AuxiliaryCall {
	return sessions.AuxiliaryCall{Model: model, Provider: provider, BaseURL: base, Profile: "default"}
}

// Every usage row of the review's session goes over on its own route: its own turns, the voice mode model's turns, what its subagents cost
// and its helper models. A helper row's calls whose cost was unknown and those a subscription covered go as calls of their own, so both
// counts stay. The counters hold nothing beyond the rows they count, so nothing else goes over
func TestCarriedTakesEveryRowOnItsRoute(t *testing.T) {
	session := &sessionsv1.Session{Model: "model-a", Provider: "provider-a", BaseUrl: "https://a.example",
		Usage: &sessionsv1.Usage{Input: 120, Output: 12, CacheRead: 5, ApiCalls: 4, EstimatedCost: 0.85, CostStatus: insights.Estimated,
			CostSource: "table"}}
	rows := []insights.Row{
		{Model: "model-a", Provider: "provider-a", BaseURL: "https://a.example", Usage: insights.Usage{Calls: 3, Input: 100, Output: 10,
			CacheRead: 5, Cost: 0.5}},
		{Model: "model-v", Provider: "provider-v", Task: speechconfig.VoiceChat, Usage: insights.Usage{Calls: 1, Input: 20, Output: 2,
			Cost: 0.1}},
		{Model: "model-a", Provider: "provider-a", BaseURL: "https://a.example", Task: "subagent", Usage: insights.Usage{Cost: 0.25}},
		{Model: "model-h", Provider: "provider-h", BaseURL: "https://h.example", Task: "compression", Usage: insights.Usage{Calls: 4,
			Input: 40, Output: 4, Reasoning: 1, Cost: 0.04, Unpriced: 1, Included: 1}},
	}
	turns := on("model-a", "provider-a", "https://a.example")
	turns.Tokens, turns.Calls, turns.Estimated, turns.CostStatus = sessions.TokenCounts{Input: 100, Output: 10, CacheRead: 5}, 3, 0.5,
		insights.Estimated
	voice := on("model-v", "provider-v", "")
	voice.Tokens, voice.Calls, voice.Estimated, voice.CostStatus = sessions.TokenCounts{Input: 20, Output: 2}, 1, 0.1, insights.Estimated
	subagents := on("model-a", "provider-a", "https://a.example")
	subagents.Estimated = 0.25
	unknown := on("model-h", "provider-h", "https://h.example")
	unknown.Calls, unknown.CostStatus = 1, insights.Unpriced
	covered := on("model-h", "provider-h", "https://h.example")
	covered.Calls, covered.CostStatus = 1, insights.Included
	helper := on("model-h", "provider-h", "https://h.example")
	helper.Tokens, helper.Calls, helper.Estimated, helper.CostStatus = sessions.TokenCounts{Input: 40, Output: 4, Reasoning: 1}, 2, 0.04,
		insights.Estimated
	want := []sessions.AuxiliaryCall{turns, voice, subagents, unknown, covered, helper}
	if got := carried(session, rows, "default"); !slices.Equal(got, want) {
		t.Errorf("the review carries %+v, want %+v", got, want)
	}
}

// What the review's counters hold beyond the rows they count, such as usage a worker reported as totals, goes over on the session's own
// model and route as written, priced as its counters say. A helper row's tokens never count toward the counters, and a helper row whose
// every call went over as unpriced leaves its tokens without a status
func TestCarriedTakesWhatTheCountersHoldBeyondTheRows(t *testing.T) {
	total, first := 0.3, 0.1
	session := &sessionsv1.Session{Model: "model-a", Provider: "provider-a", BaseUrl: "${A_URL}",
		Usage: &sessionsv1.Usage{Input: 50, Output: 5, ApiCalls: 2, EstimatedCost: total, CostStatus: insights.Unpriced, CostSource: "none"}}
	rows := []insights.Row{
		{Model: "model-a", Provider: "provider-a", BaseURL: "${A_URL}", Usage: insights.Usage{Calls: 1, Input: 20, Output: 2, Cost: first}},
		{Model: "unknown", Task: "vision", Usage: insights.Usage{Calls: 1, Input: 7, Output: 1, Unpriced: 1}},
	}
	turns := on("model-a", "provider-a", "${A_URL}")
	turns.Tokens, turns.Calls, turns.Estimated, turns.CostStatus = sessions.TokenCounts{Input: 20, Output: 2}, 1, first, insights.Estimated
	unknown := on("unknown", "", "")
	unknown.Calls, unknown.CostStatus = 1, insights.Unpriced
	tokens := on("unknown", "", "")
	tokens.Tokens = sessions.TokenCounts{Input: 7, Output: 1}
	rest := on("model-a", "provider-a", "${A_URL}")
	rest.Tokens, rest.Calls, rest.Estimated = sessions.TokenCounts{Input: 30, Output: 3}, 1, total-first
	rest.CostStatus, rest.CostSource = insights.Unpriced, "none"
	want := []sessions.AuxiliaryCall{turns, unknown, tokens, rest}
	if got := carried(session, rows, "default"); !slices.Equal(got, want) {
		t.Errorf("the review carries %+v, want %+v", got, want)
	}
}

// A row that counted tokens without a call keeps them under the status it counted them by, and a review that spent nothing carries
// nothing
func TestCarriedRowsWithoutCalls(t *testing.T) {
	rows := []insights.Row{
		{Model: "model-h", Task: "title", Usage: insights.Usage{Input: 5, Unpriced: 1}},
		{Model: "model-i", Task: "title", Usage: insights.Usage{Input: 6, Included: 1}},
		{Model: "model-j", Task: "title", Usage: insights.Usage{Input: 7}},
	}
	unknown, covered, plain := on("model-h", "", ""), on("model-i", "", ""), on("model-j", "", "")
	unknown.Tokens, unknown.CostStatus = sessions.TokenCounts{Input: 5}, insights.Unpriced
	covered.Tokens, covered.CostStatus = sessions.TokenCounts{Input: 6}, insights.Included
	plain.Tokens = sessions.TokenCounts{Input: 7}
	want := []sessions.AuxiliaryCall{unknown, covered, plain}
	if got := carried(&sessionsv1.Session{}, rows, "default"); !slices.Equal(got, want) {
		t.Errorf("the review carries %+v, want %+v", got, want)
	}
	if got := carried(&sessionsv1.Session{Model: "model-a"}, nil, "default"); got != nil {
		t.Errorf("a review that spent nothing carries %+v", got)
	}
}

// The run of a review goes on as a background review of skills, which writes held for approval name as a review's. One the user asked
// for, such as from the Memory screen, is attended, so only the gates for reviews nobody asked for stand down; one nobody asked for is not
func TestAReviewRunsAsAttendedAsTheUserAskedForIt(t *testing.T) {
	for _, attended := range []bool{true, false} {
		held := &review{Review: Review{Session: "s1", Attended: attended}, profile: "default"}
		ctx := held.scoped(context.Background())
		if !skills.Reviewing(ctx) || skills.Origin(ctx) != pending.Review {
			t.Errorf("asked for %t: the run reviews %t, its writes held as %q's", attended, skills.Reviewing(ctx), skills.Origin(ctx))
		}
		if skills.Unattended(ctx) == attended {
			t.Errorf("asked for %t: the run counts as unattended %t", attended, skills.Unattended(ctx))
		}
	}
	if skills.Reviewing(context.Background()) || skills.Unattended(context.Background()) {
		t.Error("a context of no review counts as a review")
	}
}
