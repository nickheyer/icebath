package engine

import (
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// userMessage returns a plain message of the user with the row id the store gave it, 0 for one never stored, and its uid
func userMessage(id int64, uid, text string) *sessionsv1.Message {
	return &sessionsv1.Message{Id: id, Uid: uid, Role: sessionsv1.Role_ROLE_USER, Text: text}
}

// Stored messages of the user merged into one are counted on it, the first keeping its own row id and every other one listed among the ids
// it absorbed, with the uid of each recorded once. The messages given are left as they were (upstream _merge_consecutive_users and
// _remember_absorbed_row)
func TestMergeUsersCountsTheStoredMessagesItJoins(t *testing.T) {
	given := []*sessionsv1.Message{userMessage(1, "u1", "first"), userMessage(2, "u2", "second"), userMessage(3, "u3", "third")}
	before := make([]*sessionsv1.Message, len(given))
	for i, m := range given {
		before[i] = proto.Clone(m).(*sessionsv1.Message)
	}
	out := mergeUsers(given)
	if len(out) != 1 {
		t.Fatalf("three messages of the user merged into %d", len(out))
	}
	joined := out[0]
	if joined.GetId() != 1 || joined.GetUid() != "u1" || joined.GetText() != "first" || contexts.Text(joined) != "first\n\nsecond\n\nthird" ||
		!joined.GetModelOnly() {
		t.Errorf("the merged message is %v", joined)
	}
	if joined.GetMerged() != 3 || !slices.Equal(joined.GetAbsorbedIds(), []int64{2, 3}) || !slices.Equal(joined.GetAbsorbed(), []string{"u2", "u3"}) {
		t.Errorf("the merged message counts %d stored messages, absorbed the ids %v and the uids %v", joined.GetMerged(), joined.GetAbsorbedIds(),
			joined.GetAbsorbed())
	}
	if joined.GetUnnamed() != 0 || len(joined.GetRetired()) != 0 {
		t.Errorf("a merge of stored messages counts %d unnamed messages and records %v", joined.GetUnnamed(), joined.GetRetired())
	}
	for i, m := range given {
		if !proto.Equal(m, before[i]) {
			t.Errorf("the merge changed the message it was given at %d to %v", i, m)
		}
	}
}

// A message that was never stored, folded in with text, ends the count: the merged message no longer stands for stored messages alone,
// and a stored message after it does not start the count again. An empty one leaves the text as stored, so the count goes on. A message
// without a uid records none
func TestMergeUsersEndsTheCountAtAMessageNeverStored(t *testing.T) {
	cases := []struct {
		name     string
		given    []*sessionsv1.Message
		text     string
		merged   int32
		absorbed []int64
		uids     []string
	}{
		{"typed between", []*sessionsv1.Message{userMessage(1, "u1", "first"), userMessage(0, "", "typed"), userMessage(3, "u3", "third")},
			"first\n\ntyped\n\nthird", 0, []int64{3}, []string{"u3"}},
		{"empty between", []*sessionsv1.Message{userMessage(1, "u1", "first"), userMessage(0, "", ""), userMessage(3, "u3", "third")},
			"first\n\nthird", 2, []int64{3}, []string{"u3"}},
		{"never stored first", []*sessionsv1.Message{userMessage(0, "u0", "draft"), userMessage(2, "u2", "second")},
			"draft\n\nsecond", 0, []int64{2}, []string{"u2"}},
		{"stored after an empty stored one", []*sessionsv1.Message{userMessage(1, "u1", "first"), userMessage(2, "u2", ""),
			userMessage(3, "u3", "third")}, "first\n\nthird", 3, []int64{2, 3}, []string{"u2", "u3"}},
	}
	for _, c := range cases {
		out := mergeUsers(c.given)
		if len(out) != 1 {
			t.Fatalf("%s: the messages merged into %d", c.name, len(out))
		}
		joined := out[0]
		if contexts.Text(joined) != c.text || joined.GetMerged() != c.merged || !slices.Equal(joined.GetAbsorbedIds(), c.absorbed) ||
			!slices.Equal(joined.GetAbsorbed(), c.uids) {
			t.Errorf("%s: the merged message reads %q, counts %d stored messages and absorbed the ids %v and the uids %v", c.name,
				contexts.Text(joined), joined.GetMerged(), joined.GetAbsorbedIds(), joined.GetAbsorbed())
		}
	}
}

// The merged message takes over what the message folded into it stood for: the ids it absorbed, the messages it counted and their records,
// each record copied without the mark of a message's own record. Its own row id is never listed among the ids it absorbed
func TestMergeUsersTakesOverWhatTheMergedMessageStoodFor(t *testing.T) {
	second := userMessage(2, "u2", "second")
	second.AbsorbedIds = []int64{1, 7}
	second.Unnamed = 1
	second.Absorbed = []string{"u1", "u7"}
	second.Retired = []*sessionsv1.Retired{
		{Role: sessionsv1.Role_ROLE_USER, Text: "second as stored", Own: true},
		{Role: sessionsv1.Role_ROLE_TOOL, Text: "orphan", CallId: "call-9"},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, CallIds: []string{"call-8"}},
	}
	out := mergeUsers([]*sessionsv1.Message{userMessage(1, "u1", "first"), second})
	if len(out) != 1 {
		t.Fatalf("two messages of the user merged into %d", len(out))
	}
	joined := out[0]
	if joined.GetMerged() != 2 || !slices.Equal(joined.GetAbsorbedIds(), []int64{2, 7}) || joined.GetUnnamed() != 1 {
		t.Errorf("the merged message counts %d stored messages and %d unnamed ones and absorbed the ids %v", joined.GetMerged(), joined.GetUnnamed(),
			joined.GetAbsorbedIds())
	}
	if !slices.Equal(joined.GetAbsorbed(), []string{"u2", "u7"}) {
		t.Errorf("the merged message absorbed the uids %v", joined.GetAbsorbed())
	}
	want := []*sessionsv1.Retired{
		{Role: sessionsv1.Role_ROLE_USER, Text: "second as stored"},
		{Role: sessionsv1.Role_ROLE_TOOL, Text: "orphan", CallId: "call-9"},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, CallIds: []string{"call-8"}},
	}
	if !slices.EqualFunc(joined.GetRetired(), want, func(a, b *sessionsv1.Retired) bool { return proto.Equal(a, b) }) {
		t.Errorf("the merged message records %v", joined.GetRetired())
	}
	second.Retired[2].CallIds[0] = "changed"
	if joined.GetRetired()[2].GetCallIds()[0] != "call-8" {
		t.Error("a record of the merged message shares its call ids with the message it came from")
	}
}

// Messages that are not plain messages of the user are never merged and carry no marks: a summary, a message with a picture and a reply
// between two of them
func TestMergeUsersLeavesOtherMessagesApart(t *testing.T) {
	summary := userMessage(2, "u2", "summary")
	summary.Summary = true
	picture := userMessage(4, "u4", "look")
	picture.Media = []*sessionsv1.Media{{}}
	given := []*sessionsv1.Message{
		userMessage(1, "u1", "first"),
		summary,
		userMessage(3, "u3", "third"),
		picture,
		userMessage(5, "u5", "fifth"),
		{Id: 6, Uid: "u6", Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "reply"},
		userMessage(7, "u7", "seventh"),
	}
	out := mergeUsers(given)
	if len(out) != len(given) {
		t.Fatalf("%d messages none of which merge came out as %d", len(given), len(out))
	}
	for i, m := range out {
		if m != given[i] {
			t.Errorf("the message at %d was replaced by %v", i, m)
		}
	}
}

// A rolling summary that supersedes an older marker drops it, and the messages of the user the drop left side by side merge into one that
// counts the stored messages it joins
func TestSpliceMergesTheMessagesASupersededMarkerLeftSideBySide(t *testing.T) {
	older := &sessionsv1.Message{Id: 2, Uid: "u2", Role: sessionsv1.Role_ROLE_ASSISTANT, Text: microMarker("older summary"), Summary: true}
	given := []*sessionsv1.Message{
		userMessage(1, "u1", "first"),
		older,
		userMessage(3, "u3", "third"),
		{Id: 4, Uid: "u4", Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "reply"},
		userMessage(5, "u5", "fifth"),
	}
	c := &compressor{}
	c.micro.rolling = "newer summary"
	out := c.splice(given, 3, 4, true)
	if len(out) != 3 {
		t.Fatalf("the splice left %d messages", len(out))
	}
	joined, marker := out[0], out[1]
	if contexts.Text(joined) != "first\n\nthird" || joined.GetMerged() != 2 || !slices.Equal(joined.GetAbsorbedIds(), []int64{3}) ||
		!slices.Equal(joined.GetAbsorbed(), []string{"u3"}) {
		t.Errorf("the messages the superseded marker left side by side merged into %v", joined)
	}
	if !isMicroMarker(marker) || rollingFrom(contexts.Text(marker)) != "newer summary" || !slices.Equal(marker.GetAbsorbed(), []string{"u4"}) {
		t.Errorf("the marker of the rolling summary is %v", marker)
	}
	if out[2] != given[4] {
		t.Errorf("the message after the exchange is %v", out[2])
	}
}
