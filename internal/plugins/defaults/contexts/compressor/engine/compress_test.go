package engine

import (
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// resultMessage creates a tool result message with row ID id (0 if unstored) and call ID call.
func resultMessage(id int64, call, text string) *sessionsv1.Message {
	return &sessionsv1.Message{Id: id, Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: call, Text: text}
}

// sameRecords reports whether two Retired message slices match in content and order.
func sameRecords(a, b []*sessionsv1.Retired) bool {
	return slices.EqualFunc(a, b, func(x, y *sessionsv1.Retired) bool { return proto.Equal(x, y) })
}

// Verify that dropping orphaned tool results stamps their row IDs onto the preceding surviving message without mutating inputs.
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
		t.Fatalf("sanitizer kept %d messages, want 5", len(out))
	}
	survivor := out[3]
	if survivor == given[3] || survivor.GetId() != 4 || !slices.Equal(survivor.GetAbsorbedIds(), []int64{5, 6}) {
		t.Errorf("preceding message = %v", survivor)
	}
	if survivor.GetUnnamed() != 0 || survivor.GetMerged() != 0 || len(survivor.GetRetired()) != 0 {
		t.Errorf("stored results unexpectedly counted as unnamed=%d merged=%d retired=%v", survivor.GetUnnamed(),
			survivor.GetMerged(), survivor.GetRetired())
	}
	if len(given[3].GetAbsorbedIds()) != 0 {
		t.Error("sanitizer mutated input message")
	}
	for _, i := range []int{0, 1, 2} {
		if out[i] != given[i] {
			t.Errorf("message %d replaced with %v", i, out[i])
		}
	}
	if out[4] != given[6] {
		t.Errorf("last message = %v", out[4])
	}
}

// Verify that leading orphaned tool results are stamped onto the first surviving message.
func TestSanitizePairsStampsTheFirstMessageForResultsDroppedAheadOfIt(t *testing.T) {
	given := []*sessionsv1.Message{
		resultMessage(1, "call-a", "first orphan"),
		resultMessage(2, "call-b", "second orphan"),
		userMessage(3, "u3", "hello"),
		{Id: 4, Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "hi"},
	}
	out := sanitizePairs(given)
	if len(out) != 2 {
		t.Fatalf("sanitizer kept %d messages, want 2", len(out))
	}
	if first := out[0]; first.GetId() != 3 || !slices.Equal(first.GetAbsorbedIds(), []int64{1, 2}) || first.GetUnnamed() != 0 {
		t.Errorf("first surviving message = %v", first)
	}
	if len(given[2].GetAbsorbedIds()) != 0 || out[1] != given[3] {
		t.Error("sanitizer mutated input messages")
	}
	if out := sanitizePairs([]*sessionsv1.Message{resultMessage(1, "call-a", "alone")}); len(out) != 0 {
		t.Errorf("all-orphan slice kept %v", out)
	}
}

// Verify that dropping an unstored message (Id=0) that absorbed stored rows increments Unnamed and transfers AbsorbedIds and Retired records.
func TestSanitizePairsCountsADroppedMessageNoIDNames(t *testing.T) {
	reply := func() *sessionsv1.Message {
		return &sessionsv1.Message{Id: 4, Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "looking"}
	}
	folded := resultMessage(0, "call-gone", "as stored")
	folded.Sent = "model-observed text"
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
			{Role: sessionsv1.Role_ROLE_TOOL, Text: "model-observed text", CallId: "call-gone"},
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
			t.Fatalf("%s: sanitizer kept %d messages, want 1", c.name, len(out))
		}
		survivor := out[0]
		if survivor.GetUnnamed() != c.unnamed || !slices.Equal(survivor.GetAbsorbedIds(), c.ids) || !sameRecords(survivor.GetRetired(), c.retired) {
			t.Errorf("%s: unnamed=%d absorbedIds=%v retired=%v", c.name,
				survivor.GetUnnamed(), survivor.GetAbsorbedIds(), survivor.GetRetired())
		}
		if c.survivor.GetUnnamed() != 0 || len(c.survivor.GetRetired()) != 0 || len(c.survivor.GetAbsorbedIds()) != 0 {
			t.Errorf("%s: sanitizer mutated input survivor", c.name)
		}
	}
	out := sanitizePairs([]*sessionsv1.Message{reply(), folded})
	folded.Retired[0].CallIds[0] = "changed"
	if records := out[0].GetRetired(); len(records) != 2 || records[1].GetCallIds()[0] != "call-x" {
		t.Errorf("retired record aliased input call IDs: %v", records)
	}
}

// Verify that an assistant message stripped of unanswered tool calls preserves absorbed row IDs from dropped results after it.
func TestSanitizePairsKeepsTheStampsOfAReplyItStrips(t *testing.T) {
	given := []*sessionsv1.Message{
		userMessage(1, "u1", "go"),
		{Id: 2, Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "terminal"}}},
		resultMessage(3, "call-gone", "orphan"),
		userMessage(4, "u4", "next"),
	}
	out := sanitizePairs(given)
	if len(out) != 3 {
		t.Fatalf("sanitizer kept %d messages, want 3", len(out))
	}
	stripped := out[1]
	if contexts.Text(stripped) != "(tool call removed)" || len(stripped.GetToolCalls()) != 0 || !slices.Equal(stripped.GetAbsorbedIds(), []int64{3}) {
		t.Errorf("stripped reply = %v", stripped)
	}
	if len(given[1].GetToolCalls()) != 1 || len(given[1].GetAbsorbedIds()) != 0 {
		t.Error("sanitizer mutated input reply")
	}
}

// Verify that finish preserves dropped-result stamps and clears prune rearm and pending state.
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
		t.Fatalf("finish output = %v", out)
	}
	if c.pruneRearm != (contexts.Sized{}) || c.pendingRearm != (contexts.Sized{}) || c.reclaimed != "" || c.compressions != 1 {
		t.Errorf("post-finish state: pruneRearm=%v pendingRearm=%v reclaimed=%q compressions=%d", c.pruneRearm, c.pendingRearm,
			c.reclaimed, c.compressions)
	}
}
