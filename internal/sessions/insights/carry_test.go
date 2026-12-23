package insights

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Verifies that Carried maps each usage row onto its own route and splits unpriced and included calls.
func TestCarriedTakesEveryRowOnItsRoute(t *testing.T) {
	session := &sessionsv1.Session{Model: "model-a", Provider: "provider-a", BaseUrl: "https://a.example",
		Usage: &sessionsv1.Usage{Input: 120, Output: 12, CacheRead: 5, ApiCalls: 4, EstimatedCost: 0.85, CostStatus: Estimated,
			CostSource: "table"}}
	rows := []Row{
		{Model: "model-a", Provider: "provider-a", BaseURL: "https://a.example", Usage: Usage{Calls: 3, Input: 100, Output: 10,
			CacheRead: 5, Cost: 0.5}},
		{Model: "model-v", Provider: "provider-v", Task: speechconfig.VoiceChat, Usage: Usage{Calls: 1, Input: 20, Output: 2,
			Cost: 0.1}},
		{Model: "model-a", Provider: "provider-a", BaseURL: "https://a.example", Task: "subagent", Usage: Usage{Cost: 0.25}},
		{Model: "model-h", Provider: "provider-h", BaseURL: "https://h.example", Task: "compression", Usage: Usage{Calls: 4,
			Input: 40, Output: 4, Reasoning: 1, Cost: 0.04, Unpriced: 1, Included: 1}},
	}
	want := []Carry{
		{Model: "model-a", Provider: "provider-a", BaseURL: "https://a.example", Input: 100, Output: 10, CacheRead: 5, Calls: 3,
			Estimated: 0.5, CostStatus: Estimated},
		{Task: speechconfig.VoiceChat, Model: "model-v", Provider: "provider-v", Input: 20, Output: 2, Calls: 1, Estimated: 0.1,
			CostStatus: Estimated},
		{Task: "subagent", Model: "model-a", Provider: "provider-a", BaseURL: "https://a.example", Estimated: 0.25},
		{Task: "compression", Model: "model-h", Provider: "provider-h", BaseURL: "https://h.example", Calls: 1, CostStatus: Unpriced},
		{Task: "compression", Model: "model-h", Provider: "provider-h", BaseURL: "https://h.example", Calls: 1, CostStatus: Included},
		{Task: "compression", Model: "model-h", Provider: "provider-h", BaseURL: "https://h.example", Input: 40, Output: 4, Reasoning: 1,
			Calls: 2, Estimated: 0.04, CostStatus: Estimated},
	}
	if got := Carried(session, rows); !slices.Equal(got, want) {
		t.Errorf("Carried() = %+v, want %+v", got, want)
	}
}

// Verifies that counter totals exceeding row sums are emitted on the session's model and route.
func TestCarriedTakesWhatTheCountersHoldBeyondTheRows(t *testing.T) {
	total, first := 0.3, 0.1
	session := &sessionsv1.Session{Model: "model-a", Provider: "provider-a", BaseUrl: "${A_URL}",
		Usage: &sessionsv1.Usage{Input: 50, Output: 5, ApiCalls: 2, EstimatedCost: total, CostStatus: Unpriced, CostSource: "none"}}
	rows := []Row{
		{Model: "model-a", Provider: "provider-a", BaseURL: "${A_URL}", Usage: Usage{Calls: 1, Input: 20, Output: 2, Cost: first}},
		{Model: "unknown", Task: "vision", Usage: Usage{Calls: 1, Input: 7, Output: 1, Unpriced: 1}},
	}
	want := []Carry{
		{Model: "model-a", Provider: "provider-a", BaseURL: "${A_URL}", Input: 20, Output: 2, Calls: 1, Estimated: first, CostStatus: Estimated},
		{Task: "vision", Model: "unknown", Calls: 1, CostStatus: Unpriced},
		{Task: "vision", Model: "unknown", Input: 7, Output: 1},
		{Model: "model-a", Provider: "provider-a", BaseURL: "${A_URL}", Input: 30, Output: 3, Calls: 1, Estimated: total - first,
			CostStatus: Unpriced, CostSource: "none"},
	}
	if got := Carried(session, rows); !slices.Equal(got, want) {
		t.Errorf("Carried() = %+v, want %+v", got, want)
	}
}

// Verifies that rows without calls preserve token status and empty sessions emit nothing.
func TestCarriedRowsWithoutCalls(t *testing.T) {
	rows := []Row{
		{Model: "model-h", Task: "title", Usage: Usage{Input: 5, Unpriced: 1}},
		{Model: "model-i", Task: "title", Usage: Usage{Input: 6, Included: 1}},
		{Model: "model-j", Task: "title", Usage: Usage{Input: 7}},
	}
	want := []Carry{
		{Task: "title", Model: "model-h", Input: 5, CostStatus: Unpriced},
		{Task: "title", Model: "model-i", Input: 6, CostStatus: Included},
		{Task: "title", Model: "model-j", Input: 7},
	}
	if got := Carried(&sessionsv1.Session{}, rows); !slices.Equal(got, want) {
		t.Errorf("Carried() = %+v, want %+v", got, want)
	}
	if got := Carried(&sessionsv1.Session{Model: "model-a"}, nil); got != nil {
		t.Errorf("empty session carried %+v, want nil", got)
	}
}

type stubCarrySource struct {
	chain    []string
	sessions map[string]*sessionsv1.Session
	rows     map[string][]Row
	err      error
}

func (s stubCarrySource) Lineage(context.Context, string) ([]string, error) { return s.chain, nil }

func (s stubCarrySource) Get(_ context.Context, id string) (*sessionsv1.Session, error) {
	if s.err != nil {
		return nil, s.err
	}
	if rec, ok := s.sessions[id]; ok {
		return rec, nil
	}
	return nil, &fault.NotFound{Entity: "session", ID: id}
}

func (s stubCarrySource) Usages(_ context.Context, ids []string) ([]Row, error) {
	return s.rows[ids[0]], nil
}

// Verifies that CarryLineage walks every existing segment, skips missing segments, and propagates store errors.
func TestCarryLineage(t *testing.T) {
	src := stubCarrySource{
		chain: []string{"s1", "missing", "s2"},
		sessions: map[string]*sessionsv1.Session{
			"s1": {Model: "model-a", Usage: &sessionsv1.Usage{Input: 10, ApiCalls: 1}},
			"s2": {Model: "model-b", Usage: &sessionsv1.Usage{Input: 20, ApiCalls: 1}},
		},
		rows: map[string][]Row{
			"s1": {{Model: "model-a", Usage: Usage{Calls: 1, Input: 10, Cost: 0.01}}},
		},
	}
	got, err := CarryLineage(t.Context(), src, "s2")
	if err != nil {
		t.Fatalf("CarryLineage() error = %v", err)
	}
	want := []Carry{
		{Model: "model-a", Input: 10, Calls: 1, Estimated: 0.01, CostStatus: Estimated},
		{Model: "model-b", Input: 20, Calls: 1},
	}
	if !slices.Equal(got, want) {
		t.Errorf("CarryLineage() = %+v, want %+v", got, want)
	}
	boom := errors.New("disk failure")
	if _, err := CarryLineage(t.Context(), stubCarrySource{err: boom}, "s1"); !errors.Is(err, boom) {
		t.Errorf("CarryLineage() error = %v, want %v", err, boom)
	}
}
