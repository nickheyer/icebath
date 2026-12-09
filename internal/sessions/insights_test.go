package sessions

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/sessions/insights"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// stocked is a store that lists its sessions and answers the reads of insights with what a test gives it, the read of the tool calls and
// the read of the messages shown failing when the test says so, and keeps the ids each read of what is stored was asked for
type stocked struct {
	Store
	listed                   []*sessionsv1.Session
	results                  map[string]map[string]int64
	stored                   MessageStats
	toolsFail, callsFail     bool
	resultsAsked, statsAsked []string
	// flushed counts the drains of the usage queue the report asked for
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
		return nil, 0, errors.New("the tool calls could not be read")
	}
	return map[string]int64{"terminal": 2}, len(ids), nil
}

func (s *stocked) Calls(context.Context, []string, []string) ([]Called, insights.Roles, error) {
	if s.callsFail {
		return nil, insights.Roles{}, errors.New("the messages could not be read")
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

// The report states every message the counted sessions store, by author with a role no message was stored with as zero, and the tool
// results stored of the newest sessions summed by tool across them, the most first. What is stored is read only once what is shown of
// the same sessions was, so a failed read of the messages shown or of the tool calls leaves the stored counts beside it empty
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
		t.Fatalf("the report drained the usage queue %d times before it read, want once", store.flushed)
	}
	if r.Sessions != 2 || r.StoredMessages != 10 || r.Stored != (insights.Roles{User: 4, Assistant: 6}) {
		t.Fatalf("the report of %d sessions carries %d stored messages and %+v by author, want 10 and 4 user, 6 assistant, 0 tool",
			r.Sessions, r.StoredMessages, r.Stored)
	}
	if !slices.Equal(store.statsAsked, []string{"s1", "s2"}) || !slices.Equal(store.resultsAsked, []string{"s1", "s2"}) {
		t.Fatalf("the stored messages were read of %v and the tool results of %v, want both of s1 and s2", store.statsAsked, store.resultsAsked)
	}
	if len(r.Results) != 2 || r.Results[0].Name != "terminal" || r.Results[0].Count != 3 || r.Results[0].Share != 75 ||
		r.Results[1].Name != "read_file" || r.Results[1].Count != 1 || r.Results[1].Share != 25 {
		t.Fatalf("the report carries the tool results %+v, want terminal 3 and read_file 1", r.Results)
	}
	store.callsFail, store.statsAsked = true, nil
	if r, err = host.Insights(t.Context(), store, cfg, 1, ""); err != nil {
		t.Fatal(err)
	}
	if r.StoredMessages != 0 || r.Stored != (insights.Roles{}) || store.statsAsked != nil || len(r.Results) != 2 {
		t.Fatalf("with the messages shown unread the report carries %d stored messages, %+v by author and %d tool results, and read the "+
			"stored messages of %v", r.StoredMessages, r.Stored, len(r.Results), store.statsAsked)
	}
	store.toolsFail, store.resultsAsked = true, nil
	if r, err = host.Insights(t.Context(), store, cfg, 1, ""); err != nil {
		t.Fatal(err)
	}
	if len(r.Results) != 0 || store.resultsAsked != nil || r.ToolsRead != 0 {
		t.Fatalf("with the tool calls unread the report carries the tool results %+v of %v", r.Results, store.resultsAsked)
	}
}
