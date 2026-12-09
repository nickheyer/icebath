package tools

import (
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

func hitAt(id int64, seconds int64) *sessionsv1.Hit {
	return &sessionsv1.Hit{Id: id, Time: timestamppb.New(time.Unix(seconds, 0))}
}

func hitIDs(hits []*sessionsv1.Hit) []int64 {
	out := make([]int64, len(hits))
	for i, hit := range hits {
		out[i] = hit.GetId()
	}
	return out
}

// The searches of the conversation roles and of the tool role merge by taking turns for relevance, which the two routes do not share, and
// by time and then id for a sort by time, ties keeping the conversation hit first, each at most the limit (upstream _search_rows)
func TestMergeLegsTakesTurnsForRelevanceAndMergesByTime(t *testing.T) {
	newest := [][]*sessionsv1.Hit{{hitAt(1, 30), hitAt(2, 10)}, {hitAt(3, 20), hitAt(4, 5), hitAt(5, 1)}}
	oldest := [][]*sessionsv1.Hit{{hitAt(2, 10), hitAt(1, 30)}, {hitAt(5, 1), hitAt(4, 5), hitAt(3, 20)}}
	tied := [][]*sessionsv1.Hit{{hitAt(7, 10)}, {hitAt(8, 10), hitAt(6, 10)}}
	for _, c := range []struct {
		name  string
		legs  [][]*sessionsv1.Hit
		order string
		limit int
		want  []int64
	}{
		{"relevance", newest, "", 10, []int64{1, 3, 2, 4, 5}},
		{"relevance to the limit", newest, "", 3, []int64{1, 3, 2}},
		{"newest", newest, "newest", 10, []int64{1, 3, 2, 4, 5}},
		{"oldest", oldest, "oldest", 10, []int64{5, 4, 2, 3, 1}},
		{"oldest to the limit", oldest, "oldest", 2, []int64{5, 4}},
		{"newest at one time", tied, "newest", 10, []int64{8, 7, 6}},
		{"one leg", newest[:1], "newest", 1, []int64{1}},
	} {
		if got := hitIDs(mergeLegs(c.legs, c.order, c.limit)); !slices.Equal(got, c.want) {
			t.Errorf("%s merges into %v, want %v", c.name, got, c.want)
		}
	}
}

// A row that only searched holds the words of the query because an earlier agent looked them up: an assistant row without text whose
// calls are all lookups of past sessions or of tools, alone or bridged. Any other row is history (upstream _is_search_echo)
func TestEchoIsARowThatOnlySearched(t *testing.T) {
	calling := func(text string, calls ...*sessionsv1.ToolCall) *sessionsv1.Message {
		return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text, ToolCalls: calls}
	}
	call := func(name, arguments string) *sessionsv1.ToolCall {
		return &sessionsv1.ToolCall{Id: "c1", Name: name, Arguments: arguments}
	}
	for name, c := range map[string]struct {
		m    *sessionsv1.Message
		want bool
	}{
		"a search of past sessions": {calling("", call(Name, `{"query":"deploy"}`)), true},
		"a search of tools":         {calling("", call(tools.SearchTool, `{"query":"deploy"}`)), true},
		"a bridged search":          {calling("", call(tools.CallTool, `{"calls":[{"name":"`+Name+`","arguments":{"query":"x"}}]}`)), true},
		"a bridged write":           {calling("", call(tools.CallTool, `{"calls":[{"name":"`+Name+`","arguments":{}},{"name":"write_file","arguments":{}}]}`)), false},
		"a bridge without calls":    {calling("", call(tools.CallTool, `{}`)), false},
		"a search beside a write":   {calling("", call(Name, `{}`), call("write_file", `{}`)), false},
		"a reply with text":         {calling("I looked it up", call(Name, `{}`)), false},
		"a reply without calls":     {calling(""), false},
		"a user row":                {&sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, ToolCalls: []*sessionsv1.ToolCall{call(Name, `{}`)}}, false},
		"no row":                    {nil, false},
	} {
		if got := echo(c.m); got != c.want {
			t.Errorf("%s reads as an echo %v, want %v", name, got, c.want)
		}
	}
}

// A hit left the live context in a compaction when its row was folded away or it is an original a compaction cut down
func TestCompactedHitIsFoldedOrSuperseded(t *testing.T) {
	for _, c := range []struct {
		hit     *sessionsv1.Hit
		located *sessionsv1.Message
		want    bool
	}{
		{&sessionsv1.Hit{}, &sessionsv1.Message{Compacted: true}, true},
		{&sessionsv1.Hit{Superseded: true}, &sessionsv1.Message{Removed: true}, true},
		{&sessionsv1.Hit{}, &sessionsv1.Message{Removed: true}, false},
		{&sessionsv1.Hit{}, nil, false},
	} {
		if got := compactedHit(c.hit, c.located); got != c.want {
			t.Errorf("the hit %v of the row %v reads compacted %v, want %v", c.hit, c.located, got, c.want)
		}
	}
}

// A read of a transcript with previews cuts the results as long text, even while a reply of their turn holds a media reference (upstream
// GENERIC_LARGE_TEXT_TOOL_NAMES, persistence/conversation/messages.py)
func TestSessionSearchResultsAreLongInPreviews(t *testing.T) {
	defs := registrant{}.Tools()
	if len(defs) != 1 || defs[0].Name != Name {
		t.Fatalf("the plugin declares %d tools, want %s", len(defs), Name)
	}
	if p := defs[0].Preview; p.Whole || !p.Long || len(p.Bodies) > 0 || len(p.Scalars) > 0 {
		t.Errorf("%s previews its results as %+v, want them long", Name, p)
	}
}
