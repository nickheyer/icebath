package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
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

// heldWire is a helper model wire whose every call tells entered it started, while entered has room, and answers text once the wire is
// freed, the end of the call's context when that comes first
type heldWire struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	text    string
}

func newHeldWire(text string) *heldWire {
	return &heldWire{entered: make(chan struct{}, 8), release: make(chan struct{}), text: text}
}

// free lets every call answer, once
func (w *heldWire) free() {
	w.once.Do(func() { close(w.release) })
}

// asked waits until the wire is called, failing the test when it is not
func (w *heldWire) asked(t *testing.T) {
	t.Helper()
	select {
	case <-w.entered:
	case <-time.After(lockWait):
		t.Fatal("the summarising model was never asked")
	}
}

func (w *heldWire) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{provider.ModeAnthropicMessages: func(route provider.Route) (provider.Client, error) {
		return heldCall{wire: w, route: route}, nil
	}}
}

// heldCall is one client the held wire makes for a route
type heldCall struct {
	wire  *heldWire
	route provider.Route
}

func (c heldCall) Route() provider.Route { return c.route }

func (c heldCall) Stream(ctx context.Context, _ *provider.Request, _ provider.StreamFunc) (*provider.Response, error) {
	select {
	case c.wire.entered <- struct{}{}:
	default:
	}
	select {
	case <-c.wire.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &provider.Response{FinishReason: "stop", Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: c.wire.text}}, nil
}

// microRig returns the built-in compressor as its kind makes it, with the running summary on and run every that many replies, bound to the
// session s1 of a store of the test's own on acme/big-1 with a 200,000-token window. The summarising model acme/fast-1 answers on the wire,
// which is freed as the test ends at the latest, and a nil wire leaves the engine with no helper model
func microRig(t *testing.T, every int, wire *heldWire) (contexts.Engine, *contexts.Env) {
	t.Helper()
	settings := compressorSettings(t, map[string]any{contextsconfig.MicroCompact: true, contextsconfig.MicroEveryNTurns: every})
	engine := newCompressor()
	env := &contexts.Env{Config: settings, Session: "s1", Store: newGuardStore(), Route: provider.Route{Provider: "acme", Model: "big-1"},
		Window: 200_000}
	if wire != nil {
		t.Cleanup(wire.free)
		env.Aux = auxOn(settings, wire)
	}
	engine.Bind(env)
	return engine, env
}

// microTranscript returns twelve exchanges of a user's question and a long reply, so the oldest ones lie outside the tail the running
// summary leaves alone
func microTranscript() []*sessionsv1.Message {
	var messages []*sessionsv1.Message
	for i := range 12 {
		messages = append(messages, userMessage(int64(2*i+1), fmt.Sprintf("u%d", i), strings.Repeat(fmt.Sprintf("question %d ", i), 1500)),
			&sessionsv1.Message{Id: int64(2*i + 2), Uid: fmt.Sprintf("a%d", i), Role: sessionsv1.Role_ROLE_ASSISTANT,
				Text: strings.Repeat(fmt.Sprintf("answer %d ", i), 1500)})
	}
	return messages
}

// A merge of the running summary that a stop of the turn cut short counts no turn of the cadence: with a pass every second reply, the reply
// after the stopped one runs the pass rather than waiting a whole cadence again, and the count goes on from that pass (owner's item 6;
// upstream _micro_compact_turns_since_pass, agent/micro_compaction.py:257-262, counted only by a pass that runs)
func TestAStoppedRunningSummaryCountsNoTurnOfItsCadence(t *testing.T) {
	t.Parallel()
	engine, env := microRig(t, 2, nil)
	messages := microTranscript()
	if result, err := engine.Finished(t.Context(), env, messages); result != nil || err != nil {
		t.Fatalf("the first reply of a cadence of two ran the pass: %v (%v)", result, err)
	}
	stopped, stop := context.WithCancel(t.Context())
	stop()
	if result, err := engine.Finished(stopped, env, messages); !errors.Is(err, context.Canceled) || result != nil {
		t.Fatalf("the pass the turn's stop cut short returned %v (%v), not the stop", result, err)
	}
	result, err := engine.Finished(t.Context(), env, messages)
	if err != nil || result == nil || result.Record.Method != "micro_absorbed" {
		t.Fatalf("the reply after the stopped pass came to %v (%v), not the pass", result, err)
	}
	if result, err := engine.Finished(t.Context(), env, messages); result != nil || err != nil {
		t.Errorf("the reply right after a pass ran another: %v (%v)", result, err)
	}
}

// A stop of the turn that lands after the merge answered keeps the pass's rewrite from its store, and that pass counts no turn of the
// cadence either: the reply after the stopped one runs the pass. A rewrite whose store failed while the turn went on was a pass that ran, so
// the next reply waits out the cadence (owner's item 6 to its end; RV4 fault 13: microPass keeps since and stopped, and microSettled puts the
// count back when the turn's context ended; upstream _micro_compact_turns_since_pass, agent/micro_compaction.py:257-262, counted only by a
// pass that runs)
func TestAStopAfterTheMergeAnsweredCountsNoTurnOfTheCadence(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// The turn the pass ran in was stopped before its rewrite was stored
		stopped bool
		failure string
		// The reply after runs the pass
		runs bool
	}{
		{name: "the turn was stopped", stopped: true, failure: context.Canceled.Error(), runs: true},
		{name: "the store failed while the turn went on", failure: "the session database failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			wire := newHeldWire("The user asked twelve questions about the build and each was answered.")
			wire.free()
			engine, env := microRig(t, 2, wire)
			messages := microTranscript()
			if result, err := engine.Finished(t.Context(), env, messages); result != nil || err != nil {
				t.Fatalf("the first reply of a cadence of two ran the pass: %v (%v)", result, err)
			}
			turn, stop := context.WithCancel(t.Context())
			defer stop()
			result, err := engine.Finished(turn, env, messages)
			if err != nil || result == nil || len(result.Messages) == 0 {
				t.Fatalf("the pass whose merge answered came to %v (%v), not a rewrite to store", result, err)
			}
			if c.stopped {
				stop()
			}
			engine.Settled(contexts.Outcome{Finished: true, Failure: c.failure})
			result, err = engine.Finished(t.Context(), env, messages)
			if err != nil {
				t.Fatalf("the reply after the pass that was not stored failed: %v", err)
			}
			if ran := result != nil && result.Record.Method == "micro_absorbed"; ran != c.runs {
				t.Errorf("the reply after the pass that was not stored came to %v; it runs the pass: %v", result, c.runs)
			}
		})
	}
}

// A pass whose rewrite was not stored puts back where the folding stood before it: the cursor, the rolling summary, the failures in a row
// and the summary alone the rolling summary was read back from, so a batch summary is never taken as held by a rolling summary that rolled
// back to nothing. A store the session moved on from starts the folding over, and a stored pass keeps what it moved to (owner's item 6:
// microPass saves recovered and the rollback restores it; upstream restores _pre_cursor and _pre_summary together,
// agent/micro_compaction.py:289-338)
func TestARunningSummaryRollbackPutsBackTheSummaryItWasReadFrom(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		outcome contexts.Outcome
		want    microState
	}{
		{name: "the store failed", outcome: contexts.Outcome{Finished: true, Failure: "the session database failed"},
			want: microState{cursor: 2, rolling: "", recovered: "", failures: 1, failedAt: 5}},
		{name: "the session moved on", outcome: contexts.Outcome{Finished: true, Failure: "the session changed", Stale: true},
			want: microState{cursor: 0, rolling: "", recovered: "", failures: 0, failedAt: -1}},
		{name: "stored", outcome: contexts.Outcome{Finished: true, Stored: true, Size: contexts.Sized{Tokens: 40_000}},
			want: microState{cursor: 9, rolling: "the merged summary", recovered: "uid-batch", failures: 0, failedAt: -1}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			engine, _ := microRig(t, 1, nil)
			held := engine.(*compressor)
			held.mu.Lock()
			held.micro.cursor, held.micro.rolling, held.micro.recovered, held.micro.failures, held.micro.failedAt = 9, "the merged summary",
				"uid-batch", 0, -1
			held.micro.pending = &microPass{cursor: 2, rolling: "", recovered: "", failures: 1, failedAt: 5, undo: true, outcome: "absorbed",
				began: time.Now()}
			epoch := held.micro.epoch
			held.mu.Unlock()
			engine.Settled(c.outcome)
			held.mu.Lock()
			got := held.micro
			held.mu.Unlock()
			if got.cursor != c.want.cursor || got.rolling != c.want.rolling || got.recovered != c.want.recovered ||
				got.failures != c.want.failures || got.failedAt != c.want.failedAt {
				t.Errorf("the folding stands at cursor %d, rolling %q read from %q, %d failures at %d; want cursor %d, rolling %q read from %q, "+
					"%d failures at %d", got.cursor, got.rolling, got.recovered, got.failures, got.failedAt, c.want.cursor, c.want.rolling,
					c.want.recovered, c.want.failures, c.want.failedAt)
			}
			if got.pending != nil {
				t.Error("the pass is still waiting on its store once it was settled")
			}
			if moved := got.epoch != epoch; moved != c.outcome.Stale {
				t.Errorf("the folding started over: %v, for a store the session moved on from: %v", moved, c.outcome.Stale)
			}
		})
	}
}

// A pass a compaction overtook while its merge ran ends as a stale generation that rewrites no stored message; with nothing meanwhile the
// same pass hands its rewrite to the agent to store (owner's item 6; upstream _sync_micro_compact_to_db refusing a stale generation,
// agent/micro_compaction.py:328-338, "A true no-op")
func TestAPassACompactionOvertookWritesNothing(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// meanwhile runs while the merge waits on the summarising model
		meanwhile func(engine contexts.Engine)
		stale     bool
	}{
		{name: "a compaction stored elsewhere", meanwhile: func(engine contexts.Engine) {
			engine.Settled(contexts.Outcome{Stored: true, Elsewhere: true, Size: contexts.Sized{Tokens: 30_000}})
		}, stale: true},
		{name: "nothing", meanwhile: func(contexts.Engine) {}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			wire := newHeldWire("The user asked twelve questions about the build and each was answered.")
			engine, env := microRig(t, 1, wire)
			messages := microTranscript()
			type finished struct {
				result *contexts.Result
				err    error
			}
			done := make(chan finished, 1)
			go func() {
				result, err := engine.Finished(t.Context(), env, messages)
				done <- finished{result, err}
			}()
			wire.asked(t)
			returnsAtOnce(t, "What happened while the merge ran", func() { c.meanwhile(engine) })
			wire.free()
			var got finished
			select {
			case got = <-done:
			case <-time.After(lockWait):
				t.Fatal("the pass never returned")
			}
			if got.err != nil || got.result == nil {
				t.Fatalf("the pass returned %v (%v)", got.result, got.err)
			}
			if c.stale {
				if got.result.Messages != nil || got.result.Record.Failure != "stale_generation" {
					t.Errorf("the pass a compaction overtook rewrote %d messages and failed %q, not a stale generation that writes nothing",
						len(got.result.Messages), got.result.Record.Failure)
				}
				return
			}
			if len(got.result.Messages) == 0 || got.result.Record.Method != "micro_absorbed" || got.result.Record.Failure != "" {
				t.Errorf("the pass nothing overtook came to %d messages, %q, failed %q", len(got.result.Messages), got.result.Record.Method,
					got.result.Record.Failure)
			}
		})
	}
}
