package engine

import (
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// resultMessage returns a tool result with the row id the store gave it, 0 for one never stored, answering the call id
func resultMessage(id int64, call, text string) *sessionsv1.Message {
	return &sessionsv1.Message{Id: id, Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: call, Text: text}
}

// sameRecords reports whether two lists of records of stored messages hold the same records in the same order
func sameRecords(a, b []*sessionsv1.Retired) bool {
	return slices.EqualFunc(a, b, func(x, y *sessionsv1.Retired) bool { return proto.Equal(x, y) })
}

// A tool result whose call is gone is dropped, and the message kept right before it stands for its stored message: the result's row id
// goes among the ids it absorbed. The message given is left as it was, and every other message stays the one given (upstream
// _drop_stray_tool_results and _retire_dropped_row)
func TestSanitizePairsStampsTheMessageBeforeADroppedResult(t *testing.T) {
	given := []*sessionsv1.Message{
		userMessage(1, "u1", "run it"),
		{Id: 2, Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "running", ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "terminal"}}},
		resultMessage(3, "call-1", "ok"),
		{Id: 4, Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "looking"},
		resultMessage(5, "call-gone", "late"),
		resultMessage(6, "call-lost", "later"),
		userMessage(7, "u7", "next"),
	}
	out := sanitizePairs(given)
	if len(out) != 5 {
		t.Fatalf("the sanitizer kept %d messages", len(out))
	}
	survivor := out[3]
	if survivor == given[3] || survivor.GetId() != 4 || !slices.Equal(survivor.GetAbsorbedIds(), []int64{5, 6}) {
		t.Errorf("the message before the dropped results is %v", survivor)
	}
	if survivor.GetUnnamed() != 0 || survivor.GetMerged() != 0 || len(survivor.GetRetired()) != 0 {
		t.Errorf("stored results named by their ids were counted as %d unnamed and %d merged messages with the records %v", survivor.GetUnnamed(),
			survivor.GetMerged(), survivor.GetRetired())
	}
	if len(given[3].GetAbsorbedIds()) != 0 {
		t.Error("the sanitizer stamped the message it was given")
	}
	for _, i := range []int{0, 1, 2} {
		if out[i] != given[i] {
			t.Errorf("the message at %d was replaced by %v", i, out[i])
		}
	}
	if out[4] != given[6] {
		t.Errorf("the last message is %v", out[4])
	}
}

// Tool results dropped ahead of every message kept are stood for by the first message kept, whose stored message follows theirs (upstream
// _retire_leading_drops)
func TestSanitizePairsStampsTheFirstMessageForResultsDroppedAheadOfIt(t *testing.T) {
	given := []*sessionsv1.Message{
		resultMessage(1, "call-a", "first orphan"),
		resultMessage(2, "call-b", "second orphan"),
		userMessage(3, "u3", "hello"),
		{Id: 4, Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "hi"},
	}
	out := sanitizePairs(given)
	if len(out) != 2 {
		t.Fatalf("the sanitizer kept %d messages", len(out))
	}
	if first := out[0]; first.GetId() != 3 || !slices.Equal(first.GetAbsorbedIds(), []int64{1, 2}) || first.GetUnnamed() != 0 {
		t.Errorf("the first message kept is %v", first)
	}
	if len(given[2].GetAbsorbedIds()) != 0 || out[1] != given[3] {
		t.Error("the sanitizer changed a message it was given")
	}
	if out := sanitizePairs([]*sessionsv1.Message{resultMessage(1, "call-a", "alone")}); len(out) != 0 {
		t.Errorf("a list of orphan results alone kept %v", out)
	}
}

// A dropped message without a row id that stood for stored messages is counted on the message before it when both stand for stored
// messages, its own fields recorded unless it records its own row already. The message before it then takes over the ids, the count and
// the records the dropped one carried, each record without the mark of a message's own record. A message before it that stands for no
// stored message, such as a summary, takes those over and counts nothing more (upstream _count_unnamed_row and _remember_absorbed_row)
func TestSanitizePairsCountsADroppedMessageNoIDNames(t *testing.T) {
	reply := func() *sessionsv1.Message {
		return &sessionsv1.Message{Id: 4, Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "looking"}
	}
	folded := resultMessage(0, "call-gone", "as stored")
	folded.Sent = "as the model read it"
	folded.Unnamed = 1
	folded.AbsorbedIds = []int64{9, 4}
	folded.Retired = []*sessionsv1.Retired{{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "folded", CallIds: []string{"call-x"}}}
	owning := resultMessage(0, "call-gone", "rewritten")
	owning.Unnamed = 1
	owning.Retired = []*sessionsv1.Retired{
		{Role: sessionsv1.Role_ROLE_TOOL, Text: "result as stored", CallId: "call-gone", Own: true},
		{Role: sessionsv1.Role_ROLE_USER, Text: "merged away"},
	}
	summary := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "summary", Summary: true}
	cases := []struct {
		name     string
		survivor *sessionsv1.Message
		dropped  *sessionsv1.Message
		unnamed  int32
		ids      []int64
		retired  []*sessionsv1.Retired
	}{
		{"counted with its fields", reply(), folded, 2, []int64{9}, []*sessionsv1.Retired{
			{Role: sessionsv1.Role_ROLE_TOOL, Text: "as the model read it", CallId: "call-gone"},
			{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "folded", CallIds: []string{"call-x"}},
		}},
		{"counted with its own record", reply(), owning, 2, nil, []*sessionsv1.Retired{
			{Role: sessionsv1.Role_ROLE_TOOL, Text: "result as stored", CallId: "call-gone"},
			{Role: sessionsv1.Role_ROLE_USER, Text: "merged away"},
		}},
		{"taken over by a summary", summary, folded, 1, []int64{9, 4}, []*sessionsv1.Retired{
			{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "folded", CallIds: []string{"call-x"}},
		}},
		{"never stored", reply(), resultMessage(0, "call-gone", "made here"), 0, nil, nil},
	}
	for _, c := range cases {
		out := sanitizePairs([]*sessionsv1.Message{c.survivor, c.dropped})
		if len(out) != 1 {
			t.Fatalf("%s: the sanitizer kept %d messages", c.name, len(out))
		}
		survivor := out[0]
		if survivor.GetUnnamed() != c.unnamed || !slices.Equal(survivor.GetAbsorbedIds(), c.ids) || !sameRecords(survivor.GetRetired(), c.retired) {
			t.Errorf("%s: the message before the dropped one counts %d unnamed messages, absorbed the ids %v and records %v", c.name,
				survivor.GetUnnamed(), survivor.GetAbsorbedIds(), survivor.GetRetired())
		}
		if c.survivor.GetUnnamed() != 0 || len(c.survivor.GetRetired()) != 0 || len(c.survivor.GetAbsorbedIds()) != 0 {
			t.Errorf("%s: the sanitizer stamped the message it was given", c.name)
		}
	}
	out := sanitizePairs([]*sessionsv1.Message{reply(), folded})
	folded.Retired[0].CallIds[0] = "changed"
	if records := out[0].GetRetired(); len(records) != 2 || records[1].GetCallIds()[0] != "call-x" {
		t.Errorf("a record the message before the dropped one took over shares its call ids with the dropped message: %v", records)
	}
}

// A reply whose calls all lost their results keeps the stamps of the results dropped after it when the sanitizer rewrites it
func TestSanitizePairsKeepsTheStampsOfAReplyItStrips(t *testing.T) {
	given := []*sessionsv1.Message{
		userMessage(1, "u1", "go"),
		{Id: 2, Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "terminal"}}},
		resultMessage(3, "call-gone", "orphan"),
		userMessage(4, "u4", "next"),
	}
	out := sanitizePairs(given)
	if len(out) != 3 {
		t.Fatalf("the sanitizer kept %d messages", len(out))
	}
	stripped := out[1]
	if contexts.Text(stripped) != "(tool call removed)" || len(stripped.GetToolCalls()) != 0 || !slices.Equal(stripped.GetAbsorbedIds(), []int64{3}) {
		t.Errorf("the reply that lost its calls is %v", stripped)
	}
	if len(given[1].GetToolCalls()) != 1 || len(given[1].GetAbsorbedIds()) != 0 {
		t.Error("the sanitizer changed the reply it was given")
	}
}

// A compaction carries the stamps of the results it dropped, and drops the early trim runway, also one a prune left waiting to be stored
func TestFinishCarriesTheStampsAndDropsTheRunway(t *testing.T) {
	c := &compressor{pruneRearm: contexts.Sized{Tokens: 10}, pendingRearm: contexts.Sized{Tokens: 20}, reclaimed: "prune:nothing_eligible"}
	given := []*sessionsv1.Message{
		userMessage(1, "u1", "go"),
		{Id: 2, Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "looking"},
		resultMessage(3, "call-gone", "orphan"),
		userMessage(4, "u4", "next"),
	}
	out := c.finish(given, given, len(given), false)
	if len(out) != 3 || !slices.Equal(out[1].GetAbsorbedIds(), []int64{3}) {
		t.Fatalf("the compaction left %v", out)
	}
	if c.pruneRearm != (contexts.Sized{}) || c.pendingRearm != (contexts.Sized{}) || c.reclaimed != "" || c.compressions != 1 {
		t.Errorf("the compaction left the runway %v, the waiting runway %v, the warning %q and %d compressions", c.pruneRearm, c.pendingRearm,
			c.reclaimed, c.compressions)
	}
}
