package sessions

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/sessions/insights"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// stocked is a mock Store for testing Insights message and tool stat collection.
type stocked struct {
	Store
	listed                   []*sessionsv1.Session
	results                  map[string]map[string]int64
	stored                   MessageStats
	toolsFail, callsFail     bool
	resultsAsked, statsAsked []string
	// flushed counts FlushUsage invocations.
	flushed int
}

func (s *stocked) Bare(context.Context, *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error) {
	return s.listed, false, nil
}

func (s *stocked) Usages(context.Context, []string) ([]insights.Row, error) {
	return nil, nil
}

func (s *stocked) ToolCalls(_ context.Context, ids []string) (map[string]int64, int, error) {
	if s.toolsFail {
		return nil, 0, errors.New("tool calls read failed")
	}
	return map[string]int64{"terminal": 2}, len(ids), nil
}

func (s *stocked) Calls(context.Context, []string, []string) ([]Called, insights.Roles, error) {
	if s.callsFail {
		return nil, insights.Roles{}, errors.New("messages read failed")
	}
	return nil, insights.Roles{User: 1, Assistant: 1}, nil
}

func (s *stocked) ToolResults(_ context.Context, ids []string) (map[string]map[string]int64, error) {
	s.resultsAsked = slices.Clone(ids)
	return s.results, nil
}

func (s *stocked) MessageStats(_ context.Context, ids []string) (MessageStats, error) {
	s.statsAsked = slices.Clone(ids)
	return s.stored, nil
}

func (s *stocked) FlushUsage(context.Context, time.Duration) bool {
	s.flushed++
	return true
}

// TestInsightsCarryWhatIsStored verifies Insights aggregates stored message and tool result stats and omits them if the corresponding visible read fails.
func TestInsightsCarryWhatIsStored(t *testing.T) {
	cfg, _ := filesIn(t)
	started := timestamppb.New(time.Now())
	user, assistant := int64(4), int64(6)
	store := &stocked{listed: []*sessionsv1.Session{{Id: "s1", Source: "cli", Created: started}, {Id: "s2", Source: "cli", Created: started}},
		stored:  MessageStats{Total: 10, User: &user, Assistant: &assistant},
		results: map[string]map[string]int64{"s1": {"terminal": 2, "read_file": 1}, "s2": {"terminal": 1}}}
	host := &Sessions{}
	r, err := host.Insights(t.Context(), store, cfg, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if store.flushed != 1 {
		t.Fatalf("FlushUsage called %d times, want 1", store.flushed)
	}
	if r.Sessions != 2 || r.StoredMessages != 10 || r.Stored != (insights.Roles{User: 4, Assistant: 6}) {
		t.Fatalf("report(%d sessions): StoredMessages=%d, Stored=%+v; want 10 and {User:4 Assistant:6 Tool:0}",
			r.Sessions, r.StoredMessages, r.Stored)
	}
	if !slices.Equal(store.statsAsked, []string{"s1", "s2"}) || !slices.Equal(store.resultsAsked, []string{"s1", "s2"}) {
		t.Fatalf("statsAsked=%v resultsAsked=%v, want [s1 s2] for both", store.statsAsked, store.resultsAsked)
	}
	if len(r.Results) != 2 || r.Results[0].Name != "terminal" || r.Results[0].Count != 3 || r.Results[0].Share != 75 ||
		r.Results[1].Name != "read_file" || r.Results[1].Count != 1 || r.Results[1].Share != 25 {
		t.Fatalf("Results = %+v, want terminal(3) and read_file(1)", r.Results)
	}
	store.callsFail, store.statsAsked = true, nil
	if r, err = host.Insights(t.Context(), store, cfg, 1, ""); err != nil {
		t.Fatal(err)
	}
	if r.StoredMessages != 0 || r.Stored != (insights.Roles{}) || store.statsAsked != nil || len(r.Results) != 2 {
		t.Fatalf("when Calls fails: StoredMessages=%d Stored=%+v len(Results)=%d statsAsked=%v",
			r.StoredMessages, r.Stored, len(r.Results), store.statsAsked)
	}
	store.toolsFail, store.resultsAsked = true, nil
	if r, err = host.Insights(t.Context(), store, cfg, 1, ""); err != nil {
		t.Fatal(err)
	}
	if len(r.Results) != 0 || store.resultsAsked != nil || r.ToolsRead != 0 {
		t.Fatalf("when ToolCalls fails: Results=%+v resultsAsked=%v ToolsRead=%d", r.Results, store.resultsAsked, r.ToolsRead)
	}
}
