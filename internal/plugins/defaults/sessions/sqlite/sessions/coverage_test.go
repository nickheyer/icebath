package sessions

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// coverageCompact runs compactTx inside a write transaction.
func coverageCompact(t *testing.T, st *store, id string, c compaction) error {
	t.Helper()
	c.session = id
	return st.write(t.Context(), func(tx *sql.Tx) error { return st.compactTx(t.Context(), tx, c) })
}

// coverageAppend appends messages to the session.
func coverageAppend(t *testing.T, st *store, id string, list ...*sessionsv1.Message) {
	t.Helper()
	if err := st.Append(t.Context(), id, list...); err != nil {
		t.Fatal(err)
	}
}

// coverageModel returns model-facing texts for the session in order.
func coverageModel(t *testing.T, st *store, id string) []string {
	t.Helper()
	model, err := st.Messages(t.Context(), id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(model))
	for i, m := range model {
		out[i] = contexts.Text(m)
	}
	return out
}

// coverageWatermark returns the highest active message ID for the session.
func coverageWatermark(t *testing.T, st *store, id string) int64 {
	t.Helper()
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	var watermark int64
	if err := db.QueryRowContext(t.Context(), `SELECT COALESCE(MAX(id), 0) FROM messages WHERE session_id = ? AND active = 1`, id).
		Scan(&watermark); err != nil {
		t.Fatal(err)
	}
	return watermark
}

// coverageState tracks a row's active and compacted flags.
type coverageState struct {
	active, compacted bool
}

// coverageRow holds a stored message row's state, model_only flag, and UID.
type coverageRow struct {
	id int64
	coverageState
	modelOnly bool
	uid       string
}

// coverageRows returns rows for the session filtered by text (or all rows if text is empty).
func coverageRows(t *testing.T, st *store, id, text string) []coverageRow {
	t.Helper()
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	rows, err := db.QueryContext(t.Context(), `SELECT id, active, compacted, model_only, message_uid FROM messages WHERE session_id = ?
		AND (? = '' OR content = ?) ORDER BY id`, id, text, text)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []coverageRow
	for rows.Next() {
		var r coverageRow
		if err := rows.Scan(&r.id, &r.active, &r.compacted, &r.modelOnly, &r.uid); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// coverageStates maps each row ID of the session to its coverageState.
func coverageStates(t *testing.T, st *store, id string) map[int64]coverageState {
	t.Helper()
	out := map[int64]coverageState{}
	for _, r := range coverageRows(t, st, id, "") {
		out[r.id] = r.coverageState
	}
	return out
}

// coverageRecalled counts non-model-only rows matching text that remain active or compacted.
func coverageRecalled(t *testing.T, st *store, id, text string) int {
	t.Helper()
	n := 0
	for _, r := range coverageRows(t, st, id, text) {
		if (r.active || r.compacted) && !r.modelOnly {
			n++
		}
	}
	return n
}

// coverageTurns builds four alternating user/assistant messages.
func coverageTurns() []*sessionsv1.Message {
	var out []*sessionsv1.Message
	for i := range 4 {
		role := sessionsv1.Role_ROLE_USER
		if i%2 == 1 {
			role = sessionsv1.Role_ROLE_ASSISTANT
		}
		out = append(out, plainMessage(role, fmt.Sprintf("old turn %d", i)))
	}
	return out
}

// coverageSummary creates a summary message for compaction tests.
func coverageSummary(role sessionsv1.Role, text string) *sessionsv1.Message {
	return &sessionsv1.Message{Role: role, Text: text, Summary: true}
}

var (
	coverageFolded  = coverageState{compacted: true}
	coverageRemoved = coverageState{}
)

// Verify carried non-tail messages supersede originals cleanly without duplicating user-visible rows.
func TestCompactionSupersedesTheMessagesItCarries(t *testing.T) {
	t.Parallel()
	for _, modelOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("model_only=%v", modelOnly), func(t *testing.T) {
			st, id, _, _ := compressionStore(t, "")
			prefix, suffix := plainMessage(sessionsv1.Role_ROLE_USER, "prefix"), plainMessage(sessionsv1.Role_ROLE_USER, "suffix")
			call := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "calling", ToolCalls: []*sessionsv1.ToolCall{{Id: "c1", Name: "terminal",
				Arguments: "{}"}}}
			result := resultMessage("c1", "output")
			coverageAppend(t, st, id, prefix, call, result, suffix)
			carry := func(m *sessionsv1.Message) *sessionsv1.Message {
				c := proto.Clone(m).(*sessionsv1.Message)
				c.Id, c.ModelOnly = 0, modelOnly
				return c
			}
			list := []*sessionsv1.Message{carry(prefix), {Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "SUMMARY", Summary: true, ModelOnly: true},
				carry(suffix)}
			if err := coverageCompact(t, st, id, compaction{through: math.MaxInt64, messages: list, carried: []*sessionsv1.Message{prefix, suffix}}); err != nil {
				t.Fatal(err)
			}
			states := coverageStates(t, st, id)
			superseded := coverageRemoved
			if modelOnly {
				superseded = coverageFolded
			}
			if states[prefix.GetId()] != superseded || states[suffix.GetId()] != superseded {
				t.Errorf("carried originals = %v, %v; want %v", states[prefix.GetId()], states[suffix.GetId()], superseded)
			}
			if states[call.GetId()] != coverageFolded || states[result.GetId()] != coverageFolded {
				t.Errorf("summarized messages = %v, %v; want folded", states[call.GetId()], states[result.GetId()])
			}
			if got := coverageModel(t, st, id); !slices.Equal(got, []string{"prefix", "SUMMARY", "suffix"}) {
				t.Errorf("model messages = %q", got)
			}
			shown := shownMessages(t, st, id)
			for i, original := range []*sessionsv1.Message{prefix, suffix} {
				want := list[2*i].GetId()
				if modelOnly {
					want = original.GetId()
				}
				count := 0
				for _, m := range shown {
					if m.GetText() == original.GetText() {
						count++
					}
				}
				if body := messageWithUID(shown, original.GetUid()); count != 1 || body.GetId() != want {
					t.Errorf("%q is shown %d times as row %d, want once as row %d", original.GetText(), count, body.GetId(), want)
				}
			}
		})
	}
}

// Verify resolveCarried matches by row ID or unique identity and timestamp, leaving ambiguous rows compacted.
func TestCarriedMessagesNameTheirRowByIdOrByIdentityAndTime(t *testing.T) {
	t.Parallel()
	at := func(second int) *timestamppb.Timestamp {
		return timestamppb.New(time.Date(2026, 9, 28, 10, 0, second, 250_000_000, time.UTC))
	}
	held := func(m *sessionsv1.Message, change func(*sessionsv1.Message)) *sessionsv1.Message {
		c := proto.Clone(m).(*sessionsv1.Message)
		change(c)
		return c
	}
	cases := []struct {
		name  string
		held  func(twinA, twinB, solo, tool *sessionsv1.Message) *sessionsv1.Message
		names bool
	}{
		{"id without time", func(_, _, solo, _ *sessionsv1.Message) *sessionsv1.Message {
			return held(solo, func(m *sessionsv1.Message) { m.Time = nil })
		}, true},
		{"mismatched id with unique time", func(_, twinB, solo, _ *sessionsv1.Message) *sessionsv1.Message {
			return held(solo, func(m *sessionsv1.Message) { m.Id = twinB.GetId() })
		}, true},
		{"no id and no time", func(_, _, solo, _ *sessionsv1.Message) *sessionsv1.Message {
			return held(solo, func(m *sessionsv1.Message) { m.Id, m.Time = 0, nil })
		}, false},
		{"shared timestamp", func(twinA, _, _, _ *sessionsv1.Message) *sessionsv1.Message {
			return held(twinA, func(m *sessionsv1.Message) { m.Id = 0 })
		}, false},
		{"changed tool call id", func(_, _, _, tool *sessionsv1.Message) *sessionsv1.Message {
			return held(tool, func(m *sessionsv1.Message) { m.ToolCallId = "c10" })
		}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := t.Context()
			st, id, _, _ := compressionStore(t, "")
			twinA, twinB := plainMessage(sessionsv1.Role_ROLE_USER, "twin"), plainMessage(sessionsv1.Role_ROLE_USER, "twin")
			solo, tool := plainMessage(sessionsv1.Role_ROLE_USER, "solo"), resultMessage("c9", "tool out")
			twinA.Time, twinB.Time, solo.Time, tool.Time = at(0), at(0), at(1), at(2)
			coverageAppend(t, st, id, twinA, twinB, solo, tool)
			carried := c.held(twinA, twinB, solo, tool)
			db, done, err := st.read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			resolved, err := resolveCarried(ctx, db, id, []*sessionsv1.Message{carried})
			done()
			if err != nil {
				t.Fatal(err)
			}
			var want []int64
			if c.names {
				want = []int64{solo.GetId()}
			}
			if !slices.Equal(resolved, want) {
				t.Fatalf("resolveCarried = %v, want %v", resolved, want)
			}
			copied := proto.Clone(solo).(*sessionsv1.Message)
			copied.Id = 0
			list := []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "SUMMARY", Summary: true, ModelOnly: true}, copied}
			if err := coverageCompact(t, st, id, compaction{through: math.MaxInt64, messages: list, carried: []*sessionsv1.Message{carried}}); err != nil {
				t.Fatal(err)
			}
			states := coverageStates(t, st, id)
			want0 := coverageFolded
			if c.names {
				want0 = coverageRemoved
			}
			if states[solo.GetId()] != want0 {
				t.Errorf("resolved row state = %v, want %v", states[solo.GetId()], want0)
			}
			for _, other := range []*sessionsv1.Message{twinA, twinB, tool} {
				if states[other.GetId()] != coverageFolded {
					t.Errorf("row %d is %v, want folded", other.GetId(), states[other.GetId()])
				}
			}
		})
	}
}

// Verify coverage proof compacts only covered rows and clones gaps or post-watermark messages behind the summary.
func TestAProofFoldsOnlyWhatItCoversAndMovesTheRest(t *testing.T) {
	t.Parallel()
	st, id, _, row := compressionStore(t, "")
	a, gap, c := plainMessage(sessionsv1.Role_ROLE_USER, "held a"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "unseen gap"),
		plainMessage(sessionsv1.Role_ROLE_USER, "held c")
	coverageAppend(t, st, id, a, gap, c)
	watermark := coverageWatermark(t, st, id)
	foreign := plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "foreign tail")
	coverageAppend(t, st, id, foreign)
	summary := coverageSummary(sessionsv1.Role_ROLE_ASSISTANT, "SUMMARY")
	if err := coverageCompact(t, st, id, compaction{through: watermark, messages: []*sessionsv1.Message{summary}, covered: []int64{a.GetId(), c.GetId()},
		unresolved: []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "never persisted")}}); err != nil {
		t.Fatal(err)
	}
	if got := coverageModel(t, st, id); !slices.Equal(got, []string{"SUMMARY", "unseen gap", "foreign tail"}) {
		t.Fatalf("model messages = %q", got)
	}
	model, err := st.Messages(t.Context(), id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	if ids := rowIDList(model); ids[0] != summary.GetId() || slices.Contains(ids, gap.GetId()) || slices.Contains(ids, foreign.GetId()) {
		t.Errorf("model IDs = %v, want summary %d and copies of %d and %d", ids, summary.GetId(), gap.GetId(), foreign.GetId())
	}
	states := coverageStates(t, st, id)
	if states[a.GetId()] != coverageFolded || states[c.GetId()] != coverageFolded {
		t.Errorf("covered messages = %v and %v, want folded", states[a.GetId()], states[c.GetId()])
	}
	if states[gap.GetId()] != coverageRemoved || states[foreign.GetId()] != coverageRemoved {
		t.Errorf("moved originals = %v and %v, want removed", states[gap.GetId()], states[foreign.GetId()])
	}
	var count int
	if err := row(`SELECT message_count FROM sessions WHERE id = ?`, id).Scan(&count); err != nil || count != 3 {
		t.Errorf("message_count = %d (%v), want 3", count, err)
	}
}

// Verify compaction assigns fresh row IDs to its replacement messages.
func TestCompactionStampsTheIdsOfItsMessages(t *testing.T) {
	t.Parallel()
	st, id, _, _ := compressionStore(t, "")
	one, two := plainMessage(sessionsv1.Role_ROLE_USER, "one"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "two")
	coverageAppend(t, st, id, one, two)
	watermark := coverageWatermark(t, st, id)
	coverageAppend(t, st, id, plainMessage(sessionsv1.Role_ROLE_USER, "late"))
	list := []*sessionsv1.Message{coverageSummary(sessionsv1.Role_ROLE_ASSISTANT, "SUMMARY"), plainMessage(sessionsv1.Role_ROLE_USER, "kept")}
	if err := coverageCompact(t, st, id, compaction{through: watermark, messages: list}); err != nil {
		t.Fatal(err)
	}
	model, err := st.Messages(t.Context(), id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	if len(model) != 3 || !slices.Equal(rowIDList(model[:2]), rowIDList(list)) {
		t.Fatalf("model IDs = %v, want prefix %v", rowIDList(model), rowIDList(list))
	}
	for _, m := range list {
		if m.GetId() == one.GetId() || m.GetId() == two.GetId() {
			t.Errorf("replacement message reused original ID %d", m.GetId())
		}
	}
}

// Verify an empty proof preserves all active messages behind the summary.
func TestAnEmptyProofKeepsEveryActiveMessage(t *testing.T) {
	t.Parallel()
	st, id, _, _ := compressionStore(t, "")
	coverageAppend(t, st, id, plainMessage(sessionsv1.Role_ROLE_USER, "one"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "two"))
	if err := coverageCompact(t, st, id, compaction{through: math.MaxInt64, messages: []*sessionsv1.Message{coverageSummary(sessionsv1.Role_ROLE_ASSISTANT,
		"SUMMARY")}, covered: []int64{}}); err != nil {
		t.Fatal(err)
	}
	if got := coverageModel(t, st, id); !slices.Equal(got, []string{"SUMMARY", "one", "two"}) {
		t.Errorf("model messages = %q", got)
	}
}

// Verify unresolved held messages determine whether compaction uses the proof or falls back to the watermark.
func TestHeldMessagesWithoutAnIdDecideBetweenTheProofAndTheWatermark(t *testing.T) {
	t.Parallel()
	picture := []*sessionsv1.Media{{MimeType: "image/png", Data: []byte{1, 2, 3}}}
	cases := []struct {
		name string
		held *sessionsv1.Message
		want []string
	}{
		{"unique match", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "first", Version: "v"}, []string{"SUMMARY", "dup", "dup"}},
		{"unpersisted message", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "nowhere"}, []string{"SUMMARY", "first", "dup", "dup"}},
		{"persisted message with no match", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "nowhere", Version: "v"},
			[]string{"SUMMARY"}},
		{"ambiguous text", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "dup"}, []string{"SUMMARY"}},
		{"persisted message with media", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "first", Media: picture, Version: "v"},
			[]string{"SUMMARY"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st, id, _, _ := compressionStore(t, "")
			first, dupA, dupB := plainMessage(sessionsv1.Role_ROLE_USER, "first"), plainMessage(sessionsv1.Role_ROLE_USER, "dup"),
				plainMessage(sessionsv1.Role_ROLE_USER, "dup")
			coverageAppend(t, st, id, first, dupA, dupB)
			if err := coverageCompact(t, st, id, compaction{through: math.MaxInt64, messages: []*sessionsv1.Message{coverageSummary(sessionsv1.Role_ROLE_ASSISTANT,
				"SUMMARY")}, covered: []int64{}, unresolved: []*sessionsv1.Message{c.held}}); err != nil {
				t.Fatal(err)
			}
			if got := coverageModel(t, st, id); !slices.Equal(got, c.want) {
				t.Fatalf("model messages = %q, want %q", got, c.want)
			}
			if len(c.want) == 1 {
				states := coverageStates(t, st, id)
				for _, m := range []*sessionsv1.Message{first, dupA, dupB} {
					if states[m.GetId()] != coverageFolded {
						t.Errorf("row %d = %v, want folded by watermark", m.GetId(), states[m.GetId()])
					}
				}
			}
		})
	}
}

// Verify a compaction rejected due to a held compression lock modifies neither messages nor model_config.
func TestARefusedProvedCompactionChangesNothing(t *testing.T) {
	t.Parallel()
	st, id, exec, row := compressionStore(t, "")
	one, two := plainMessage(sessionsv1.Role_ROLE_USER, "one"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "two")
	coverageAppend(t, st, id, one, two)
	exec(`INSERT INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES (?, 'owner', ?, ?)`, id, now(), now()+300)
	before, model := coverageStates(t, st, id), coverageModel(t, st, id)
	err := coverageCompact(t, st, id, compaction{through: math.MaxInt64, messages: []*sessionsv1.Message{coverageSummary(sessionsv1.Role_ROLE_ASSISTANT,
		"SUMMARY")}, holder: "intruder", carried: []*sessionsv1.Message{two}, covered: []int64{one.GetId()}, patch: map[string]any{"_usage_anchor": 9}})
	if !errors.Is(err, fault.ErrCompressionInProgress) {
		t.Fatalf("locked compaction err = %v", err)
	}
	if after := coverageStates(t, st, id); !maps.Equal(after, before) || !slices.Equal(coverageModel(t, st, id), model) {
		t.Errorf("refused compaction changed rows to %v", after)
	}
	var config sql.NullString
	if err := row(`SELECT model_config FROM sessions WHERE id = ?`, id).Scan(&config); err != nil || strings.Contains(config.String, "_usage_anchor") {
		t.Errorf("refused compaction wrote model_config %q (%v)", config.String, err)
	}
}

// Verify messages stored above the watermark that are already carried in the compaction are not duplicated.
func TestAMessageCarriedPastTheWatermarkIsStoredOnce(t *testing.T) {
	t.Parallel()
	summaryText := "[CONTEXT COMPACTION] summary of the earlier turns"
	for _, agent := range []bool{false, true} {
		t.Run(fmt.Sprintf("model_only=%v", agent), func(t *testing.T) {
			ctx := t.Context()
			st, id, _, _ := compressionStore(t, "")
			turns := coverageTurns()
			coverageAppend(t, st, id, turns...)
			watermark := coverageWatermark(t, st, id)
			steer := plainMessage(sessionsv1.Role_ROLE_USER, "steer during the summary call")
			reply := plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "reply during the summary call")
			coverageAppend(t, st, id, steer, reply)
			model, err := st.Messages(ctx, id, sessions.Model)
			if err != nil {
				t.Fatal(err)
			}
			held := model[len(model)-2:]
			summary := coverageSummary(sessionsv1.Role_ROLE_USER, summaryText)
			if agent {
				list := []*sessionsv1.Message{summary}
				for _, m := range held {
					copied := proto.Clone(m).(*sessionsv1.Message)
					copied.Id, copied.ModelOnly = 0, true
					list = append(list, copied)
				}
				if err := st.Compact(ctx, id, watermark, compressionRevision(t, st, id), list, nil, nil); err != nil {
					t.Fatal(err)
				}
			} else if err := coverageCompact(t, st, id, compaction{through: watermark, messages: append([]*sessionsv1.Message{summary}, held...),
				tail: 2}); err != nil {
				t.Fatal(err)
			}
			if got := coverageModel(t, st, id); !slices.Equal(got, []string{summaryText, steer.GetText(), reply.GetText()}) {
				t.Fatalf("model messages = %q", got)
			}
			for _, original := range []*sessionsv1.Message{steer, reply} {
				rows := coverageRows(t, st, id, original.GetText())
				if len(rows) != 2 || rows[0].id != original.GetId() || rows[0].active || !rows[1].active || rows[0].uid != rows[1].uid {
					t.Fatalf("%q rows = %v, want original and one active copy with same uid", original.GetText(), rows)
				}
				if rows[0].compacted != agent || rows[1].modelOnly != agent {
					t.Errorf("%q: original compacted=%v, copy model_only=%v, want %v", original.GetText(), rows[0].compacted,
						rows[1].modelOnly, agent)
				}
				if n := coverageRecalled(t, st, id, original.GetText()); n != 1 {
					t.Errorf("%q recalled %d times, want 1", original.GetText(), n)
				}
			}
			states := coverageStates(t, st, id)
			for _, turn := range turns {
				if states[turn.GetId()] != coverageFolded {
					t.Errorf("%q is %v, want folded", turn.GetText(), states[turn.GetId()])
				}
			}
		})
	}
}

// Verify carried messages never drop distinct concurrent rows sharing text, timestamp, or UID.
func TestACollidingStoredMessageIsNeverDropped(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, _, _ := compressionStore(t, "")
	coverageAppend(t, st, id, coverageTurns()...)
	at := func(second float64) *timestamppb.Timestamp { return timestamppb.New(fromSeconds(second)) }
	ok := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "ok", Time: at(1000)}
	draft := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "draft answer", Time: at(1001)}
	coverageAppend(t, st, id, ok, draft)
	heldOK, heldDraft := proto.Clone(ok).(*sessionsv1.Message), proto.Clone(draft).(*sessionsv1.Message)
	watermark := coverageWatermark(t, st, id)
	coverageAppend(t, st, id, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "ok", Time: at(1000)},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "edited answer", Time: at(1002), Uid: draft.GetUid()},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "continue", Time: at(1003)})
	list := []*sessionsv1.Message{coverageSummary(sessionsv1.Role_ROLE_USER, "summary"), heldOK, heldDraft, plainMessage(sessionsv1.Role_ROLE_USER, "continue")}
	if err := coverageCompact(t, st, id, compaction{through: watermark, messages: list, tail: 3}); err != nil {
		t.Fatal(err)
	}
	live := coverageModel(t, st, id)
	if count := len(slices.DeleteFunc(slices.Clone(live), func(text string) bool { return text != "ok" })); count != 2 || !slices.Contains(live, "edited answer") {
		t.Errorf("model messages = %q, want two 'ok' and 'edited answer'", live)
	}
	every, err := st.Messages(ctx, id, sessions.All)
	if err != nil {
		t.Fatal(err)
	}
	kept := 0
	for _, m := range every {
		if m.GetText() == "continue" && !m.GetRemoved() {
			kept++
		}
	}
	if kept != 2 {
		t.Errorf("%d rows have 'continue', want 2", kept)
	}
}

// Verify rewritten carries claim their stored row only when the message carries the current row version.
func TestARewrittenCarryClaimsOnlyWhatTheCompressorRewrote(t *testing.T) {
	t.Parallel()
	summaryText := "[CONTEXT COMPACTION] summary of the earlier turns"
	for _, versioned := range []bool{false, true} {
		t.Run(fmt.Sprintf("versioned=%v", versioned), func(t *testing.T) {
			st, id, _, _ := compressionStore(t, "")
			coverageAppend(t, st, id, coverageTurns()...)
			watermark := coverageWatermark(t, st, id)
			text := "steer during the summary call"
			if versioned {
				text = "  " + text
			}
			steer := plainMessage(sessionsv1.Role_ROLE_USER, text)
			coverageAppend(t, st, id, steer)
			merged := "[prior]\n" + text + "\n\n" + summaryText
			copied := proto.Clone(steer).(*sessionsv1.Message)
			copied.Sent, copied.Summary = merged, true
			if !versioned {
				copied.Version = ""
			}
			if err := coverageCompact(t, st, id, compaction{through: watermark, messages: []*sessionsv1.Message{copied}, tail: 1}); err != nil {
				t.Fatal(err)
			}
			want := []string{merged}
			if !versioned {
				want = append(want, text)
			}
			if got := coverageModel(t, st, id); !slices.Equal(got, want) {
				t.Fatalf("model messages = %q, want %q", got, want)
			}
			if n := coverageRecalled(t, st, id, text); n == 0 {
				t.Errorf("stored text %q missing from recalled view", text)
			}
			if versioned {
				if state := coverageStates(t, st, id)[steer.GetId()]; state != coverageFolded {
					t.Errorf("carried row = %v, want folded", state)
				}
			}
		})
	}
}

// Verify repaired-history commits prove coverage of merged/dropped rows while keeping unheld concurrent messages visible.
func TestARepairedHistoryCommitFoldsOnlyTheHeldMessages(t *testing.T) {
	t.Parallel()
	const summaryText = "summary of the held rows"
	user, assistant := sessionsv1.Role_ROLE_USER, sessionsv1.Role_ROLE_ASSISTANT
	say := plainMessage
	calling := func(text, call string) *sessionsv1.Message {
		return &sessionsv1.Message{Role: assistant, Text: text, ToolCalls: []*sessionsv1.ToolCall{{Id: call, Name: "terminal", Arguments: "{}"}}}
	}
	unseen := func() []*sessionsv1.Message {
		return []*sessionsv1.Message{say(user, "UNSEEN_USER"), say(assistant, "UNSEEN_REPLY")}
	}
	cases := []struct {
		name         string
		unseen       func() []*sessionsv1.Message
		suffix, late func() []*sessionsv1.Message
		render       bool
		want         []string
		tail         int
	}{
		{name: "merged user message with gateway timestamps", unseen: unseen, render: true,
			suffix: func() []*sessionsv1.Message {
				return []*sessionsv1.Message{say(user, "U2"), say(user, "U3"), say(assistant, "A3")}
			},
			want: []string{summaryText, "UNSEEN_USER", "UNSEEN_REPLY"}},
		{name: "dropped message resolved without watermark fallback", unseen: unseen,
			suffix: func() []*sessionsv1.Message {
				return []*sessionsv1.Message{say(user, "U2"), say(assistant, "A2"), resultMessage("killed", "ORPHAN"), say(user, "U3"), say(assistant, "A3")}
			},
			want: []string{summaryText, "UNSEEN_USER", "UNSEEN_REPLY"}},
		{name: "composed drops record each row once", unseen: unseen,
			suffix: func() []*sessionsv1.Message {
				return []*sessionsv1.Message{say(user, "U2"), calling("tool setup", "z"), resultMessage("z", "answer z"), calling("", "a"), calling("", "b"),
					say(user, "U3"), say(assistant, "A3")}
			},
			want: []string{summaryText, "UNSEEN_USER", "UNSEEN_REPLY"}},
		{name: "adjacent user messages across a drop", unseen: unseen,
			suffix: func() []*sessionsv1.Message {
				return []*sessionsv1.Message{say(user, "U2"), resultMessage("orphan", "orphan"), say(user, "U3"), say(assistant, "A3")}
			},
			want: []string{summaryText, "UNSEEN_USER", "UNSEEN_REPLY"}},
		{name: "folded assistant text does not claim later message",
			suffix: func() []*sessionsv1.Message {
				return []*sessionsv1.Message{say(user, "U2"), say(assistant, "A2"), say(assistant, "A2b"), say(user, "U3"), say(assistant, "A3")}
			},
			late: func() []*sessionsv1.Message {
				return []*sessionsv1.Message{say(user, "UNSEEN_USER"), say(assistant, "A2\nA2b")}
			},
			want: []string{summaryText, "UNSEEN_USER", "A2\nA2b"}},
		{name: "watermark tail widens for dropped messages behind carried row", tail: 3,
			suffix: func() []*sessionsv1.Message {
				return []*sessionsv1.Message{say(user, "U2"), say(assistant, "A2"), resultMessage("killed", "ORPHAN"), resultMessage("killed", "ORPHAN"),
					say(user, "U3"), say(assistant, "A3")}
			},
			want: []string{summaryText, "A2", "U3", "A3"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := t.Context()
			st, id, _, _ := compressionStore(t, "")
			coverageAppend(t, st, id, say(user, "U1"), say(assistant, "A1"))
			held, err := st.Messages(ctx, id, sessions.Model)
			if err != nil {
				t.Fatal(err)
			}
			var others []*sessionsv1.Message
			if c.unseen != nil {
				others = c.unseen()
			}
			coverageAppend(t, st, id, append(others, c.suffix()...)...)
			model, err := st.Messages(ctx, id, sessions.Model)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range model[len(held)+len(others):] {
				m.Id = 0
				held = append(held, m)
			}
			watermark := coverageWatermark(t, st, id)
			held = alternated(held)
			if c.render {
				for _, m := range held[2:] {
					if m.GetRole() == user {
						m.Text = "[Mon 2026-09-28 10:00:00 UTC] " + m.GetText()
					}
				}
			}
			if c.late != nil {
				coverageAppend(t, st, id, c.late()...)
			}
			covered := []int64{}
			var unresolved []*sessionsv1.Message
			for _, m := range held {
				if m.GetId() > 0 {
					covered = append(covered, m.GetId())
				} else {
					unresolved = append(unresolved, m)
				}
				covered = append(covered, m.GetAbsorbedIds()...)
			}
			list := append([]*sessionsv1.Message{say(user, summaryText)}, held[len(held)-c.tail:]...)
			if err := coverageCompact(t, st, id, compaction{through: watermark, messages: list, tail: c.tail, covered: covered,
				unresolved: unresolved}); err != nil {
				t.Fatal(err)
			}
			live := coverageModel(t, st, id)
			if !slices.Equal(live, c.want) {
				t.Fatalf("model messages = %q, want %q", live, c.want)
			}
			for _, text := range live {
				if n := coverageRecalled(t, st, id, text); n != 1 {
					t.Errorf("%q recalled %d times, want 1", text, n)
				}
			}
		})
	}
}

// Verify provedCoverage matches merged runs and retired records using either display or model text.
func TestMergedRunsAndRecordsMatchEitherText(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, _, _ := compressionStore(t, "")
	first := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "first", Sent: "first as sent"}
	orphan := resultMessage("x", "orphan")
	orphan.Sent = "orphan as sent"
	second := plainMessage(sessionsv1.Role_ROLE_USER, "second")
	coverageAppend(t, st, id, first, orphan, second)
	compressed := contexts.Rewritten(first, "first as sent\n\nsecond")
	compressed.Id, compressed.Merged, compressed.Unnamed = 0, 2, 1
	compressed.Retired = []*sessionsv1.Retired{{Role: sessionsv1.Role_ROLE_TOOL, Text: "orphan as sent", CallId: "x"}}
	repaired := proto.Clone(first).(*sessionsv1.Message)
	repaired.Id, repaired.Text, repaired.Sent, repaired.Version, repaired.Merged, repaired.Unnamed = 0, "first\n\nsecond", "", "", 2, 1
	repaired.Retired = []*sessionsv1.Retired{{Role: sessionsv1.Role_ROLE_TOOL, Text: "orphan", CallId: "x"}}
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	for name, held := range map[string]*sessionsv1.Message{"compressor": compressed, "repair": repaired} {
		ids, mergedAway, proved, err := provedCoverage(ctx, db, id, []int64{}, []*sessionsv1.Message{held}, math.MaxInt64)
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(ids)
		if want := []int64{first.GetId(), orphan.GetId(), second.GetId()}; !proved || !slices.Equal(ids, want) {
			t.Errorf("%s: proved=%v ids=%v, want %v", name, proved, ids, want)
		}
		if !mergedAway[second.GetId()] || !mergedAway[orphan.GetId()] || mergedAway[first.GetId()] {
			t.Errorf("%s: mergedAway = %v, want second and orphan", name, mergedAway)
		}
	}
	short := proto.Clone(repaired).(*sessionsv1.Message)
	short.Unnamed = 2
	if _, _, proved, err := provedCoverage(ctx, db, id, []int64{}, []*sessionsv1.Message{short}, math.MaxInt64); err != nil || proved {
		t.Errorf("unnamed count > retired records stayed proved=%v (%v)", proved, err)
	}
	if _, _, proved, err := provedCoverage(ctx, db, id, nil, []*sessionsv1.Message{repaired}, math.MaxInt64); err != nil || proved {
		t.Errorf("nil covered stayed proved=%v (%v)", proved, err)
	}
	if matches, err := retiredMatches(ctx, db, id, repaired.GetRetired()[0], orphan.GetId()-1); err != nil || len(matches) != 0 {
		t.Errorf("retiredMatches matched %v past watermark (%v)", matches, err)
	}
}

// Verify ambiguous merged user runs return found=false.
func TestAMergedRunTwoRunsShareNamesNothing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, _, _ := compressionStore(t, "")
	coverageAppend(t, st, id, plainMessage(sessionsv1.Role_ROLE_USER, "a"), plainMessage(sessionsv1.Role_ROLE_USER, "b"),
		plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "reply"), plainMessage(sessionsv1.Role_ROLE_USER, "a"), plainMessage(sessionsv1.Role_ROLE_USER, "b"))
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	held := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "a\n\nb", Merged: 2}
	if run, found, err := mergedRun(ctx, db, id, held, math.MaxInt64); err != nil || found || run != nil {
		t.Errorf("ambiguous run returned %v, %v (%v)", run, found, err)
	}
	held.Merged = 3
	if run, found, err := mergedRun(ctx, db, id, held, math.MaxInt64); err != nil || !found || len(run) != 0 {
		t.Errorf("unmatched run of 3 returned %v, %v (%v)", run, found, err)
	}
	if run, found, err := mergedRun(ctx, db, id, plainMessage(sessionsv1.Role_ROLE_USER, "a"), math.MaxInt64); err != nil || !found || len(run) != 0 {
		t.Errorf("unmerged message returned %v, %v (%v)", run, found, err)
	}
}

// Verify holdsAsBlock checks line boundaries across all occurrences.
func TestHoldsAsBlock(t *testing.T) {
	t.Parallel()
	cases := []struct {
		inner, outer string
		want         bool
	}{
		{"a", "x\na\ny", true},
		{"a", "xa", false},
		{"a", "ab\n", false},
		{"steer", "[prior]\n  steer \t\n\nSUMMARY", true},
		{"a", "ba\n a", true},
		{"a b", "a b c", false},
		{"two\nlines", "head\ntwo\nlines\ntail", true},
		{"x", "\x1cx\x1f", true},
	}
	for _, c := range cases {
		if got := holdsAsBlock(c.inner, c.outer); got != c.want {
			t.Errorf("holdsAsBlock(%q, %q) = %v, want %v", c.inner, c.outer, got, c.want)
		}
	}
}

// Verify imagesReplaced detects valid partial or full media stripping with a single-line note.
func TestImagesReplaced(t *testing.T) {
	t.Parallel()
	one, two := &sessionsv1.Media{MimeType: "image/png", Data: []byte{1}}, &sessionsv1.Media{MimeType: "image/png", Data: []byte{2}}
	stored := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "  look", Media: []*sessionsv1.Media{one, two}}
	note := "[Attached image stripped after compression]"
	rewrite := func(text string, media ...*sessionsv1.Media) *sessionsv1.Message {
		out := contexts.Rewritten(stored, text)
		out.Media = media
		return out
	}
	cases := []struct {
		name string
		held *sessionsv1.Message
		want bool
	}{
		{"all media stripped", rewrite("look\n" + note), true},
		{"one media item kept", rewrite("look\n"+note, two), true},
		{"unowned media item kept", rewrite("look\n"+note, &sessionsv1.Media{MimeType: "image/png", Data: []byte{3}}), false},
		{"all media kept", rewrite("look\n"+note, one, two), false},
		{"multi-line note", rewrite("look\nmore\n" + note), false},
		{"modified text", rewrite("look again\n" + note), false},
		{"empty note", rewrite("look\n "), false},
	}
	for _, c := range cases {
		if got := imagesReplaced(stored, c.held); got != c.want {
			t.Errorf("%s: imagesReplaced = %v, want %v", c.name, got, c.want)
		}
	}
	blank := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Media: []*sessionsv1.Media{one}}
	if !imagesReplaced(blank, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Sent: "[screenshot removed to save context]"}) {
		t.Error("media-only message was not matched by replacement note")
	}
}

// Verify stripStamps strips leading gateway timestamps and trailing whitespace.
func TestStripStamps(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"[Mon 2026-09-28 10:00:00 UTC] [2026-09-28T10:00:00+02:00]  hi": "hi",
		"[Mon 2026-09-28 10:00:00] hi":                                  "hi",
		"[Mon 2026-09-28 10:00:00 Europe/Paris]\x1chi":                  "hi",
		"[not a stamp] hi":                   "[not a stamp] hi",
		"hi [Mon 2026-09-28 10:00:00] there": "hi [Mon 2026-09-28 10:00:00] there",
		"[mon 2026-09-28 10:00:00] hi":       "[mon 2026-09-28 10:00:00] hi",
	}
	for text, want := range cases {
		if got := stripStamps(text); got != want {
			t.Errorf("stripStamps(%q) = %q, want %q", text, got, want)
		}
	}
}

// Verify tailOriginals, uncountedMerged, and carriedTailSlots calculations.
func TestTailWindowsAndCounts(t *testing.T) {
	t.Parallel()
	summarized := []int64{1, 2, 3, 4, 5, 6}
	for _, c := range []struct {
		merged map[int64]bool
		want   []int64
	}{
		{nil, []int64{5, 6}},
		{map[int64]bool{5: true}, []int64{4, 5, 6}},
		{map[int64]bool{4: true, 5: true}, []int64{3, 4, 5, 6}},
		{map[int64]bool{1: true, 2: true, 3: true, 4: true, 5: true, 6: true}, summarized},
	} {
		if got := tailOriginals(summarized, 2, c.merged); !slices.Equal(got, c.want) {
			t.Errorf("tailOriginals with %v merged away = %v, want %v", c.merged, got, c.want)
		}
	}
	tail := []*sessionsv1.Message{{Merged: 3, AbsorbedIds: []int64{9}}, {Unnamed: 2}, {Id: 5, Unnamed: 4, Merged: 4}, {Merged: 0}, {Unnamed: -1}}
	if got := uncountedMerged(tail); got != 3 {
		t.Errorf("uncountedMerged = %d, want 3", got)
	}
	if got := carriedTailSlots(map[int64]int{10: 3, 11: 1}, 4, 2); got != 1 {
		t.Errorf("carriedTailSlots = %d, want 1", got)
	}
	if got := carriedTailSlots(map[int64]int{10: 3}, 4, 0); got != 0 {
		t.Errorf("carriedTailSlots without a tail = %d, want 0", got)
	}
}

// Verify merged user messages match stored runs and non-matching counts fall back to the watermark.
func TestAMergedUserRunIsNamedAndAnUnheldMessageMoves(t *testing.T) {
	t.Parallel()
	user, assistant := sessionsv1.Role_ROLE_USER, sessionsv1.Role_ROLE_ASSISTANT
	cases := []struct {
		name   string
		text   string
		merged int32
		want   []string
	}{
		{"run of two", "alpha\n\nbeta", 2, []string{"SUMMARY", "other surface"}},
		{"unmatched run", "alpha\n\ngamma", 2, []string{"SUMMARY"}},
		{"count of one", "alpha", 1, []string{"SUMMARY"}},
		{"negative count", "alpha", -1, []string{"SUMMARY"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st, id, _, _ := compressionStore(t, "")
			alpha, beta := plainMessage(user, "alpha"), plainMessage(user, "beta")
			other, reply := plainMessage(assistant, "other surface"), plainMessage(assistant, "reply")
			coverageAppend(t, st, id, alpha, beta, other, reply)
			watermark := coverageWatermark(t, st, id)
			merged := &sessionsv1.Message{Role: user, Text: c.text, Version: "v", Merged: c.merged}
			if err := coverageCompact(t, st, id, compaction{through: watermark, messages: []*sessionsv1.Message{coverageSummary(assistant, "SUMMARY")},
				covered: []int64{reply.GetId()}, unresolved: []*sessionsv1.Message{merged}}); err != nil {
				t.Fatal(err)
			}
			if got := coverageModel(t, st, id); !slices.Equal(got, c.want) {
				t.Fatalf("case %s model messages = %q, want %q", c.name, got, c.want)
			}
			states := coverageStates(t, st, id)
			folded := []*sessionsv1.Message{alpha, beta, reply}
			if len(c.want) == 1 {
				folded = append(folded, other)
			} else if states[other.GetId()] != coverageRemoved {
				t.Errorf("unheld message = %v, want removed", states[other.GetId()])
			}
			for _, m := range folded {
				if states[m.GetId()] != coverageFolded {
					t.Errorf("%q is %v, want folded", m.GetText(), states[m.GetId()])
				}
			}
		})
	}
}

// Verify retired records disambiguate dropped messages by tool call ID.
func TestARecordNamesTheDroppedMessageByItsCallID(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, call string
		want       []string
	}{
		{"matching call id", "x", []string{"SUMMARY", "other surface"}},
		{"unmatched call id", "z", []string{"SUMMARY"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st, id, _, _ := compressionStore(t, "")
			ask, orphan := plainMessage(sessionsv1.Role_ROLE_USER, "ask"), resultMessage("x", "same")
			other, kept := plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "other surface"), resultMessage("y", "same")
			coverageAppend(t, st, id, ask, orphan, other, kept)
			watermark := coverageWatermark(t, st, id)
			survivor := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "ask", Version: "v",
				Retired: []*sessionsv1.Retired{{Role: sessionsv1.Role_ROLE_TOOL, Text: "same", CallId: c.call}}}
			if err := coverageCompact(t, st, id, compaction{through: watermark, messages: []*sessionsv1.Message{
				coverageSummary(sessionsv1.Role_ROLE_ASSISTANT, "SUMMARY")}, covered: []int64{kept.GetId()},
				unresolved: []*sessionsv1.Message{survivor}}); err != nil {
				t.Fatal(err)
			}
			if got := coverageModel(t, st, id); !slices.Equal(got, c.want) {
				t.Fatalf("retired case %s model messages = %q, want %q", c.name, got, c.want)
			}
			states := coverageStates(t, st, id)
			folded := []*sessionsv1.Message{ask, orphan, kept}
			if len(c.want) == 1 {
				folded = append(folded, other)
			} else if states[other.GetId()] != coverageRemoved {
				t.Errorf("unheld message = %v, want removed", states[other.GetId()])
			}
			for _, m := range folded {
				if states[m.GetId()] != coverageFolded {
					t.Errorf("row %d (%q) is %v, want folded", m.GetId(), m.GetText(), states[m.GetId()])
				}
			}
		})
	}
}

// Verify own retired records identify assistant-folded rows in the tail and hide absorbed messages from display.
func TestAFoldedMessagesOwnRecordNamesItInTheTail(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, _, _ := compressionStore(t, "")
	user, assistant := sessionsv1.Role_ROLE_USER, sessionsv1.Role_ROLE_ASSISTANT
	q, one, two, next := plainMessage(user, "q"), plainMessage(assistant, "part one"), plainMessage(assistant, "part two"), plainMessage(user, "next")
	coverageAppend(t, st, id, q, one, two, next)
	watermark := coverageWatermark(t, st, id)
	survivor := &sessionsv1.Message{Role: assistant, Text: "part one\n\npart two", Version: "v", Retired: []*sessionsv1.Retired{
		{Role: assistant, Text: "part one", Own: true}, {Role: assistant, Text: "part two"}}}
	covered := []int64{q.GetId(), next.GetId()}
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ids, mergedAway, proved, err := provedCoverage(ctx, db, id, covered, []*sessionsv1.Message{survivor}, watermark)
	done()
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(ids)
	if want := []int64{q.GetId(), one.GetId(), two.GetId(), next.GetId()}; !proved || !slices.Equal(ids, want) {
		t.Fatalf("proved=%v ids=%v, want %v", proved, ids, want)
	}
	if !maps.Equal(mergedAway, map[int64]bool{two.GetId(): true}) {
		t.Fatalf("mergedAway = %v, want [%d]", mergedAway, two.GetId())
	}
	if got, want := tailOriginals(ids, 2, mergedAway), []int64{one.GetId(), two.GetId(), next.GetId()}; !slices.Equal(got, want) {
		t.Fatalf("tailOriginals = %v, want %v", got, want)
	}
	carriedFold := &sessionsv1.Message{Role: assistant, Text: "part one\n\npart two", Uid: one.GetUid(), Absorbed: []string{two.GetUid()}}
	carriedNext := &sessionsv1.Message{Role: user, Text: "next", Uid: next.GetUid()}
	if err := coverageCompact(t, st, id, compaction{through: watermark, messages: []*sessionsv1.Message{coverageSummary(assistant, "SUMMARY"),
		carriedFold, carriedNext}, tail: 2, covered: covered, unresolved: []*sessionsv1.Message{survivor}}); err != nil {
		t.Fatal(err)
	}
	if got, want := coverageModel(t, st, id), []string{"SUMMARY", "part one\n\npart two", "next"}; !slices.Equal(got, want) {
		t.Fatalf("model messages = %q, want %q", got, want)
	}
	states := coverageStates(t, st, id)
	if states[q.GetId()] != coverageFolded {
		t.Errorf("pre-tail message = %v, want folded", states[q.GetId()])
	}
	for _, m := range []*sessionsv1.Message{one, next} {
		if states[m.GetId()] != coverageRemoved {
			t.Errorf("%q = %v, want removed", m.GetText(), states[m.GetId()])
		}
	}
	if states[two.GetId()] != coverageRemoved {
		t.Errorf("folded message %q = %v, want removed", two.GetText(), states[two.GetId()])
	}
	for _, m := range shownMessages(t, st, id) {
		if m.GetText() == two.GetText() {
			t.Errorf("display still shows absorbed message %q", two.GetText())
		}
	}
}

// Verify watermark fallback widens the carried tail by unabsorbed merged and unnamed row counts.
func TestTheWatermarkTailWidensByWhatACarriedMessageStandsFor(t *testing.T) {
	t.Parallel()
	user, assistant := sessionsv1.Role_ROLE_USER, sessionsv1.Role_ROLE_ASSISTANT
	cases := []struct {
		name    string
		marks   func(first, joined *sessionsv1.Message)
		reached bool
	}{
		{"merged", func(_, joined *sessionsv1.Message) { joined.Merged = 2 }, true},
		{"unnamed", func(_, joined *sessionsv1.Message) { joined.Unnamed = 1 }, true},
		{"merged and listed", func(first, joined *sessionsv1.Message) { joined.Merged, joined.AbsorbedIds = 2, []int64{first.GetId()} }, false},
		{"none", func(_, _ *sessionsv1.Message) {}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st, id, _, _ := compressionStore(t, "")
			a, b, r := plainMessage(user, "a"), plainMessage(user, "b"), plainMessage(assistant, "r")
			coverageAppend(t, st, id, a, b, r)
			watermark := coverageWatermark(t, st, id)
			joined := &sessionsv1.Message{Role: user, Text: "a\n\nb", Uid: a.GetUid(), Absorbed: []string{b.GetUid()}}
			c.marks(a, joined)
			list := []*sessionsv1.Message{coverageSummary(assistant, "SUMMARY"), joined, {Role: assistant, Text: "r", Uid: r.GetUid()}}
			if err := coverageCompact(t, st, id, compaction{through: watermark, messages: list, tail: 2}); err != nil {
				t.Fatal(err)
			}
			if got, want := coverageModel(t, st, id), []string{"SUMMARY", "a\n\nb", "r"}; !slices.Equal(got, want) {
				t.Fatalf("watermark model messages = %q, want %q", got, want)
			}
			states := coverageStates(t, st, id)
			first := coverageFolded
			if c.reached {
				first = coverageRemoved
			}
			if states[a.GetId()] != first || states[r.GetId()] != coverageRemoved {
				t.Errorf("first=%v reply=%v, want %v and removed", states[a.GetId()], states[r.GetId()], first)
			}
			if states[b.GetId()] != coverageRemoved {
				t.Errorf("merged message %q = %v, want removed", b.GetText(), states[b.GetId()])
			}
		})
	}
}

// Verify model-only tail copies leave original rows compacted and shown to the user.
func TestAModelOnlyTailCopyLeavesTheMergedMessageShown(t *testing.T) {
	t.Parallel()
	user, assistant := sessionsv1.Role_ROLE_USER, sessionsv1.Role_ROLE_ASSISTANT
	st, id, _, _ := compressionStore(t, "")
	a, b, r := plainMessage(user, "a"), plainMessage(user, "b"), plainMessage(assistant, "r")
	coverageAppend(t, st, id, a, b, r)
	watermark := coverageWatermark(t, st, id)
	list := []*sessionsv1.Message{coverageSummary(assistant, "SUMMARY"),
		{Role: user, Text: "a\n\nb", Uid: a.GetUid(), Absorbed: []string{b.GetUid()}, ModelOnly: true},
		{Role: assistant, Text: "r", Uid: r.GetUid(), ModelOnly: true}}
	if err := coverageCompact(t, st, id, compaction{through: watermark, messages: list, tail: 2}); err != nil {
		t.Fatal(err)
	}
	if got, want := coverageModel(t, st, id), []string{"SUMMARY", "a\n\nb", "r"}; !slices.Equal(got, want) {
		t.Fatalf("model-only tail messages = %q, want %q", got, want)
	}
	states := coverageStates(t, st, id)
	shown := shownMessages(t, st, id)
	for _, m := range []*sessionsv1.Message{a, b, r} {
		if states[m.GetId()] != coverageFolded {
			t.Errorf("%q = %v, want folded", m.GetText(), states[m.GetId()])
		}
		if body := messageWithUID(shown, m.GetUid()); body.GetId() != m.GetId() {
			t.Errorf("%q shown as row %d, want %d", m.GetText(), body.GetId(), m.GetId())
		}
	}
}

// Verify row identity includes media attachments across resolveCarried, keptAsStored, and carriedTail.
func TestARowIdentityHoldsItsPictures(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, _, _ := compressionStore(t, "")
	at := timestamppb.New(time.Date(2026, 9, 28, 10, 0, 0, 0, time.UTC))
	red, blue := &sessionsv1.Media{MimeType: "image/png", Data: []byte{1}}, &sessionsv1.Media{MimeType: "image/png", Data: []byte{2}}
	green := &sessionsv1.Media{MimeType: "image/png", Data: []byte{3}}
	withRed := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "look", Media: []*sessionsv1.Media{red}, Time: at}
	withBlue := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "look", Media: []*sessionsv1.Media{blue}, Time: at}
	coverageAppend(t, st, id, withRed, withBlue)
	copyOf := func(picture *sessionsv1.Media, row int64) *sessionsv1.Message {
		c := proto.Clone(withRed).(*sessionsv1.Message)
		c.Media, c.Id = []*sessionsv1.Media{picture}, row
		return c
	}
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	for _, c := range []struct {
		name string
		held *sessionsv1.Message
		want []int64
	}{
		{"matching id and media", copyOf(red, withRed.GetId()), []int64{withRed.GetId()}},
		{"matching id with sibling media", copyOf(blue, withRed.GetId()), []int64{withBlue.GetId()}},
		{"no id with matching media", copyOf(red, 0), []int64{withRed.GetId()}},
		{"no id with unknown media", copyOf(green, 0), nil},
	} {
		got, err := resolveCarried(ctx, db, id, []*sessionsv1.Message{c.held})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: resolveCarried = %v, want %v", c.name, got, c.want)
		}
	}
	for picture, want := range map[*sessionsv1.Media]bool{red: true, blue: false} {
		if kept, err := keptAsStored(ctx, db, id, copyOf(picture, withRed.GetId())); err != nil || kept != want {
			t.Errorf("keptAsStored(%v) = %v (%v), want %v", picture.GetData(), kept, err, want)
		}
	}
	for picture, want := range map[*sessionsv1.Media]int{red: 1, blue: 0} {
		held := copyOf(picture, 0)
		held.Version = ""
		claims, rewritten, err := carriedTail(ctx, db, id, []int64{withRed.GetId()}, []*sessionsv1.Message{held})
		if err != nil {
			t.Fatal(err)
		}
		if len(claims) != want || len(rewritten) != 0 {
			t.Errorf("carriedTail(%v) claims=%v rewritten=%v, want %d claims", picture.GetData(), claims, rewritten, want)
		}
	}
}
