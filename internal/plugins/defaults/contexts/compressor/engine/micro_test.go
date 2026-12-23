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

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// userMessage creates a plain user message with row ID id (0 if unstored) and uid.
func userMessage(id int64, uid, text string) *sessionsv1.Message {
	return &sessionsv1.Message{Id: id, Uid: uid, Role: sessionsv1.Role_ROLE_USER, Text: text}
}

// Verify that mergeUsers merges consecutive plain user messages, updates Merged/AbsorbedIds/Absorbed, and leaves inputs unmodified.
func TestMergeUsersCountsTheStoredMessagesItJoins(t *testing.T) {
	given := []*sessionsv1.Message{userMessage(1, "u1", "first"), userMessage(2, "u2", "second"), userMessage(3, "u3", "third")}
	before := make([]*sessionsv1.Message, len(given))
	for i, m := range given {
		before[i] = proto.Clone(m).(*sessionsv1.Message)
	}
	out := mergeUsers(given)
	if len(out) != 1 {
		t.Fatalf("mergeUsers returned %d messages, want 1", len(out))
	}
	joined := out[0]
	if joined.GetId() != 1 || joined.GetUid() != "u1" || joined.GetText() != "first" || contexts.Text(joined) != "first\n\nsecond\n\nthird" ||
		!joined.GetModelOnly() {
		t.Errorf("merged message = %v", joined)
	}
	if joined.GetMerged() != 3 || !slices.Equal(joined.GetAbsorbedIds(), []int64{2, 3}) || !slices.Equal(joined.GetAbsorbed(), []string{"u2", "u3"}) {
		t.Errorf("merged=%d absorbedIds=%v absorbed=%v", joined.GetMerged(), joined.GetAbsorbedIds(),
			joined.GetAbsorbed())
	}
	if joined.GetUnnamed() != 0 || len(joined.GetRetired()) != 0 {
		t.Errorf("unexpected unnamed=%d retired=%v", joined.GetUnnamed(), joined.GetRetired())
	}
	for i, m := range given {
		if !proto.Equal(m, before[i]) {
			t.Errorf("mergeUsers mutated input message %d: %v", i, m)
		}
	}
}

// Verify that merging an unstored non-empty user message resets Merged to 0 while empty unstored messages preserve Merged count.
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
			t.Fatalf("%s: mergeUsers returned %d messages, want 1", c.name, len(out))
		}
		joined := out[0]
		if contexts.Text(joined) != c.text || joined.GetMerged() != c.merged || !slices.Equal(joined.GetAbsorbedIds(), c.absorbed) ||
			!slices.Equal(joined.GetAbsorbed(), c.uids) {
			t.Errorf("%s: text=%q merged=%d absorbedIds=%v absorbed=%v", c.name,
				contexts.Text(joined), joined.GetMerged(), joined.GetAbsorbedIds(), joined.GetAbsorbed())
		}
	}
}

// Verify that mergeUsers transfers AbsorbedIds, Unnamed, and Retired records from absorbed messages without duplicating the survivor's ID.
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
		t.Fatalf("mergeUsers returned %d messages, want 1", len(out))
	}
	joined := out[0]
	if joined.GetMerged() != 2 || !slices.Equal(joined.GetAbsorbedIds(), []int64{2, 7}) || joined.GetUnnamed() != 1 {
		t.Errorf("merged=%d unnamed=%d absorbedIds=%v", joined.GetMerged(), joined.GetUnnamed(),
			joined.GetAbsorbedIds())
	}
	if !slices.Equal(joined.GetAbsorbed(), []string{"u2", "u7"}) {
		t.Errorf("absorbed=%v", joined.GetAbsorbed())
	}
	want := []*sessionsv1.Retired{
		{Role: sessionsv1.Role_ROLE_USER, Text: "second as stored"},
		{Role: sessionsv1.Role_ROLE_TOOL, Text: "orphan", CallId: "call-9"},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, CallIds: []string{"call-8"}},
	}
	if !slices.EqualFunc(joined.GetRetired(), want, func(a, b *sessionsv1.Retired) bool { return proto.Equal(a, b) }) {
		t.Errorf("retired=%v, want %v", joined.GetRetired(), want)
	}
	second.Retired[2].CallIds[0] = "changed"
	if joined.GetRetired()[2].GetCallIds()[0] != "call-8" {
		t.Error("retired record aliased input call IDs")
	}
}

// Verify that summaries, media-bearing user messages, and assistant messages are not merged.
func TestMergeUsersKeepsSummariesMediaAndRepliesSeparate(t *testing.T) {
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
		t.Fatalf("mergeUsers returned %d messages, want %d", len(out), len(given))
	}
	for i, m := range out {
		if m != given[i] {
			t.Errorf("message %d replaced with %v", i, m)
		}
	}
}

// Verify that splice drops superseded rolling markers and merges user messages that become adjacent.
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
		t.Fatalf("splice returned %d messages, want 3", len(out))
	}
	joined, marker := out[0], out[1]
	if contexts.Text(joined) != "first\n\nthird" || joined.GetMerged() != 2 || !slices.Equal(joined.GetAbsorbedIds(), []int64{3}) ||
		!slices.Equal(joined.GetAbsorbed(), []string{"u3"}) {
		t.Errorf("merged user message = %v", joined)
	}
	if !isMicroMarker(marker) || rollingFrom(contexts.Text(marker)) != "newer summary" || !slices.Equal(marker.GetAbsorbed(), []string{"u4"}) {
		t.Errorf("rolling marker = %v", marker)
	}
	if out[2] != given[4] {
		t.Errorf("trailing message = %v", out[2])
	}
}

// heldWire is an auxiliary transport double that signals entered on each call and blocks until released or cancelled.
type heldWire struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	text    string
}

func newHeldWire(text string) *heldWire {
	return &heldWire{entered: make(chan struct{}, 8), release: make(chan struct{}), text: text}
}

// free unblocks all waiting calls.
func (w *heldWire) free() {
	w.once.Do(func() { close(w.release) })
}

// asked waits for Stream to be called or fails on timeout.
func (w *heldWire) asked(t *testing.T) {
	t.Helper()
	select {
	case <-w.entered:
	case <-time.After(lockWait):
		t.Fatal("summary model wire was never called")
	}
}

func (w *heldWire) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{provider.ModeAnthropicMessages: func(route provider.Route) (provider.Client, error) {
		return heldCall{wire: w, route: route}, nil
	}}
}

// heldCall is a provider.Client backed by heldWire.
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

// microRig creates a compressor with micro-compaction enabled every `every` turns on acme/big-1.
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

// microTranscript generates 12 long user/assistant pairs so earlier exchanges fall outside the protected tail.
func microTranscript() []*sessionsv1.Message {
	var messages []*sessionsv1.Message
	for i := range 12 {
		messages = append(messages, userMessage(int64(2*i+1), fmt.Sprintf("u%d", i), strings.Repeat(fmt.Sprintf("question %d ", i), 1500)),
			&sessionsv1.Message{Id: int64(2*i + 2), Uid: fmt.Sprintf("a%d", i), Role: sessionsv1.Role_ROLE_ASSISTANT,
				Text: strings.Repeat(fmt.Sprintf("answer %d ", i), 1500)})
	}
	return messages
}

// Verify that a cancelled Finished call does not advance the micro-compaction turn cadence.
func TestAStoppedRunningSummaryCountsNoTurnOfItsCadence(t *testing.T) {
	t.Parallel()
	engine, env := microRig(t, 2, nil)
	messages := microTranscript()
	if result, err := engine.Finished(t.Context(), env, messages); result != nil || err != nil {
		t.Fatalf("first turn of cadence=2 unexpectedly ran: (%v, %v)", result, err)
	}
	stopped, stop := context.WithCancel(t.Context())
	stop()
	if result, err := engine.Finished(stopped, env, messages); !errors.Is(err, context.Canceled) || result != nil {
		t.Fatalf("cancelled Finished = (%v, %v), want (nil, context.Canceled)", result, err)
	}
	result, err := engine.Finished(t.Context(), env, messages)
	if err != nil || result == nil || result.Record.Method != "micro_absorbed" {
		t.Fatalf("post-cancel Finished = (%v, %v), want micro_absorbed", result, err)
	}
	if result, err := engine.Finished(t.Context(), env, messages); result != nil || err != nil {
		t.Errorf("turn immediately after pass unexpectedly ran: (%v, %v)", result, err)
	}
}

// Verify that cancelling a turn before Settled restores the micro-compaction cadence, whereas a store error while active does not.
func TestAStopAfterTheMergeAnsweredCountsNoTurnOfTheCadence(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// stopped cancels the turn context before Settled runs.
		stopped bool
		failure string
		// runs indicates the next turn should trigger micro-compaction.
		runs bool
	}{
		{name: "turn cancelled before commit", stopped: true, failure: context.Canceled.Error(), runs: true},
		{name: "store error on active turn", failure: "session database error"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			wire := newHeldWire("The user asked twelve questions about the build and each was answered.")
			wire.free()
			engine, env := microRig(t, 2, wire)
			messages := microTranscript()
			if result, err := engine.Finished(t.Context(), env, messages); result != nil || err != nil {
				t.Fatalf("first turn of cadence=2 unexpectedly ran: (%v, %v)", result, err)
			}
			turn, stop := context.WithCancel(t.Context())
			defer stop()
			result, err := engine.Finished(turn, env, messages)
			if err != nil || result == nil || len(result.Messages) == 0 {
				t.Fatalf("Finished = (%v, %v), want message rewrite", result, err)
			}
			if c.stopped {
				stop()
			}
			engine.Settled(contexts.Outcome{Finished: true, Failure: c.failure})
			result, err = engine.Finished(t.Context(), env, messages)
			if err != nil {
				t.Fatalf("subsequent Finished failed: %v", err)
			}
			if ran := result != nil && result.Record.Method == "micro_absorbed"; ran != c.runs {
				t.Errorf("subsequent Finished ran=%v, want %v (%v)", ran, c.runs, result)
			}
		})
	}
}

// Verify that failed micro-compaction commits restore cursor, rolling summary, recovered UID, and failure counters, while stale commits reset cursor.
func TestARunningSummaryRollbackPutsBackTheSummaryItWasReadFrom(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		outcome contexts.Outcome
		want    microState
	}{
		{name: "store failure", outcome: contexts.Outcome{Finished: true, Failure: "session database error"},
			want: microState{cursor: 2, rolling: "", recovered: "", failures: 1, failedAt: 5}},
		{name: "stale session", outcome: contexts.Outcome{Finished: true, Failure: "session changed", Stale: true},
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
				t.Errorf("micro state = (cursor=%d rolling=%q recovered=%q failures=%d failedAt=%d), want (cursor=%d rolling=%q recovered=%q failures=%d failedAt=%d)",
					got.cursor, got.rolling, got.recovered, got.failures, got.failedAt, c.want.cursor, c.want.rolling,
					c.want.recovered, c.want.failures, c.want.failedAt)
			}
			if got.pending != nil {
				t.Error("pending pass not cleared after Settled")
			}
			if moved := got.epoch != epoch; moved != c.outcome.Stale {
				t.Errorf("epoch changed=%v, want %v (stale)", moved, c.outcome.Stale)
			}
		})
	}
}

// Verify that a micro-compaction pass superseded by an external compaction during its merge call returns stale_generation with no rewrite.
func TestAPassACompactionOvertookWritesNothing(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// meanwhile runs while the merge call is blocked on the wire.
		meanwhile func(engine contexts.Engine)
		stale     bool
	}{
		{name: "external compaction settled", meanwhile: func(engine contexts.Engine) {
			engine.Settled(contexts.Outcome{Stored: true, Elsewhere: true, Size: contexts.Sized{Tokens: 30_000}})
		}, stale: true},
		{name: "no concurrent compaction", meanwhile: func(contexts.Engine) {}},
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
			returnsAtOnce(t, "concurrent event during merge", func() { c.meanwhile(engine) })
			wire.free()
			var got finished
			select {
			case got = <-done:
			case <-time.After(lockWait):
				t.Fatal("Finished timed out")
			}
			if got.err != nil || got.result == nil {
				t.Fatalf("Finished = (%v, %v)", got.result, got.err)
			}
			if c.stale {
				if got.result.Messages != nil || got.result.Record.Failure != "stale_generation" {
					t.Errorf("superseded pass returned %d messages, failure=%q; want nil, stale_generation",
						len(got.result.Messages), got.result.Record.Failure)
				}
				return
			}
			if len(got.result.Messages) == 0 || got.result.Record.Method != "micro_absorbed" || got.result.Record.Failure != "" {
				t.Errorf("pass returned %d messages, method=%q failure=%q", len(got.result.Messages), got.result.Record.Method,
					got.result.Record.Failure)
			}
		})
	}
}
