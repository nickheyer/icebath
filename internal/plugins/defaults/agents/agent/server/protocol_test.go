package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// watched follows session id as client in the background and returns the events it receives, until the test ends.
func watched(t *testing.T, a *Agent, id, client string) (<-chan *agentv1.WatchResponse, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	events := make(chan *agentv1.WatchResponse, 1024)
	go a.Watch(ctx, id, client, func(event *agentv1.WatchResponse) error {
		select {
		case events <- event:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	return events, cancel
}

// awaited returns the first event of events that match accepts, failing the test when none arrives within three seconds. what names
// the event in the failure.
func awaited(t *testing.T, events <-chan *agentv1.WatchResponse, what string,
	match func(*agentv1.WatchResponse) bool) *agentv1.WatchResponse {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case event := <-events:
			if match(event) {
				return event
			}
		case <-deadline:
			t.Fatalf("never received %s", what)
			return nil
		}
	}
}

// replied sends text to the rig's session from window and waits until the model was asked and the reply ended.
func replied(t *testing.T, w *windowRig, window, text string) {
	t.Helper()
	if _, err := w.remoteClient(window).Send(t.Context(), &agentv1.SendRequest{Profile: "default", SessionId: w.id, Text: text}); err != nil {
		t.Fatal(err)
	}
	w.wire.next(t)
	waitIdle(t, w.run(t))
}

// TestTheSnapshotEndsWithTheFanOut verifies that an opening snapshot starts with the cursor, carries the reply's whole fan-out of
// subagents (the running one as a start and the finished one as a complete event), and ends with snapshot_end, so a client never
// guesses where it ends.
func TestTheSnapshotEndsWithTheFanOut(t *testing.T) {
	w := newWindowRig(t)
	r := w.run(t)
	r.mu.Lock()
	r.fanout.apply(&agentv1.Subagent{Kind: "start", Id: "child-1", Goal: "read the notes"}, w.id)
	r.fanout.apply(&agentv1.Subagent{Kind: "start", Id: "child-2", Goal: "check the build"}, w.id)
	r.fanout.apply(&agentv1.Subagent{Kind: "complete", Id: "child-2", Status: "failed"}, w.id)
	r.mu.Unlock()
	events, _ := watched(t, w.a, w.id, windowA)
	first := awaited(t, events, "the first event", func(*agentv1.WatchResponse) bool { return true })
	if first.GetCursor() == nil {
		t.Fatalf("the stream opened with %v, want the cursor", first)
	}
	kinds := map[string]string{}
	end := awaited(t, events, "the end of the snapshot", func(event *agentv1.WatchResponse) bool {
		if sub := event.GetSubagent(); sub != nil {
			kinds[sub.GetId()] = sub.GetKind()
		}
		return event.GetSnapshotEnd() != nil
	})
	if end.GetSnapshotEnd().GetBusy() {
		t.Errorf("snapshot_end says busy for an idle session")
	}
	if kinds["child-1"] != "start" || kinds["child-2"] != "complete" {
		t.Errorf("the snapshot's subagents = %v, want child-1 start and child-2 complete", kinds)
	}
}

// TestAFanOutIsSavedOnceItsWorkEnds verifies the fan-out rules: a reply that ends with a subagent in flight saves nothing until its
// last subagent completes, a fan-out is saved once, and the live fan-out ranks running before failed before completed.
func TestAFanOutIsSavedOnceItsWorkEnds(t *testing.T) {
	var f fanout
	f.apply(&agentv1.Subagent{Kind: "spawn_requested", DelegationId: "d1", TaskIndex: 0, Goal: "first"}, "s1")
	f.apply(&agentv1.Subagent{Kind: "start", Id: "b", Goal: "second", TaskIndex: 1}, "s1")
	f.apply(&agentv1.Subagent{Kind: "start", Id: "c", Goal: "third", TaskIndex: 2}, "s1")
	if got := f.agents[0].GetId(); got != "d1:0" {
		t.Errorf("a subagent without an id is merged under %q, want d1:0", got)
	}
	f.apply(&agentv1.Subagent{Kind: "complete", Id: "c", Status: "failed", Summary: "it broke"}, "s1")
	current := f.current("s1")
	if ranked := []string{current.GetSubagents()[0].GetStatus(), current.GetSubagents()[2].GetStatus()}; ranked[0] != "running" &&
		ranked[0] != "queued" || ranked[1] != "failed" {
		t.Errorf("current ranks %v, want those in flight before the failed one", ranked)
	}
	if tree := f.finish("s1"); tree != nil || !f.closing {
		t.Fatalf("finish with subagents in flight = %v, closing %v; want nothing saved and closing", tree, f.closing)
	}
	if tree := f.apply(&agentv1.Subagent{Kind: "complete", Id: "b"}, "s1"); tree != nil {
		t.Fatalf("a fan-out was saved while %q was still in flight", "d1:0")
	}
	tree := f.apply(&agentv1.Subagent{Kind: "complete", Id: "d1:0", Status: "completed"}, "s1")
	if tree == nil || len(tree.GetSubagents()) != 3 || tree.GetSessionId() != "s1" || tree.GetLabel() != "first · second · third" {
		t.Fatalf("the fan-out saved at its last completion = %v, want its three subagents and their goals as label", tree)
	}
	if again := f.finish("s1"); again != nil || len(f.agents) != 0 {
		t.Fatalf("a fan-out was saved twice: %v", again)
	}
	f.apply(&agentv1.Subagent{Kind: "thinking", Id: "late"}, "s1")
	if len(f.agents) != 0 {
		t.Errorf("a progress event started a subagent the fan-out never saw start")
	}
}

// TestTakenInputIsNoticedTyped verifies that a message sent while a reply runs is acknowledged with a typed notice of how it was taken,
// whose words a client never has to read. The default mode redirects the reply while its model call is in flight. The profile's
// busy_input_mode, which a settings write changes, decides for every new session (its Apply is NewSessions: a running session keeps the
// mode it started with until /busy changes it, which busy_test.go proves with the real command).
func TestTakenInputIsNoticedTyped(t *testing.T) {
	w := newWindowRig(t)
	release := w.wire.hold()
	defer func() { release() }()
	events, _ := watched(t, w.a, w.id, windowA)
	awaited(t, events, "the end of the snapshot", func(event *agentv1.WatchResponse) bool { return event.GetSnapshotEnd() != nil })
	client := w.remoteClient(windowA)
	sendTo := func(session, text string) {
		t.Helper()
		if _, err := client.Send(t.Context(), &agentv1.SendRequest{Profile: "default", SessionId: session, Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	// taken waits on events for the acknowledgement of a message with text, of one of kinds, and checks its words are the kind's own. A
	// failure names every other notice and whether a reply was running, so it says what the session did instead.
	taken := func(events <-chan *agentv1.WatchResponse, session, text string, kinds ...agentv1.NoticeKind) {
		t.Helper()
		var others []string
		deadline := time.After(3 * time.Second)
		for {
			select {
			case event := <-events:
				notice := event.GetNoted()
				switch {
				case slices.Contains(kinds, notice.GetKind()):
					steered := ""
					if notice.GetKind() == agentv1.NoticeKind_NOTICE_KIND_STEERED {
						steered = text
					}
					if want := takenWords(lang.English(), notice.GetKind(), steered); notice.GetText() != want {
						t.Errorf("the %s acknowledgement says %q, want %q", notice.GetKind(), notice.GetText(), want)
					}
					return
				case notice != nil:
					others = append(others, notice.GetKind().String()+": "+notice.GetText())
				case event.GetNotice() != "":
					others = append(others, "notice: "+event.GetNotice())
				}
			case <-deadline:
				r, err := w.a.run(session)
				if err != nil {
					t.Fatal(err)
				}
				r.mu.Lock()
				running := r.busy
				r.mu.Unlock()
				t.Fatalf("%q got no acknowledgement of %v (a reply running: %v, other notices: %q)", text, kinds, running, others)
			}
		}
	}
	// By default a message sent during a reply corrects it: the model call in flight restarts with it, or the reply reads it at its
	// next step when the call cannot restart.
	sendTo(w.id, "first")
	w.wire.next(t)
	sendTo(w.id, "second")
	taken(events, w.id, "second", agentv1.NoticeKind_NOTICE_KIND_REDIRECTED, agentv1.NoticeKind_NOTICE_KIND_STEERED)
	// The reply ends, and what its corrected model calls asked of the provider is left behind.
	release()
	waitIdle(t, w.run(t))
	for len(w.wire.arrived) > 0 {
		<-w.wire.arrived
	}
	// A settings write makes queue the profile's mode: a session started after it queues a message sent during its first reply.
	if err := w.cfg.In("default").Set(agentconfig.BusyInputMode, agentconfig.BusyQueue); err != nil {
		t.Fatal(err)
	}
	release = w.wire.hold()
	started, err := client.Send(t.Context(), &agentv1.SendRequest{Profile: "default", Text: "fourth",
		Start: &agentv1.NewSession{Directory: t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	fresh := started.GetSessionId()
	later, _ := watched(t, w.a, fresh, windowA)
	awaited(t, later, "the end of the new session's snapshot", func(event *agentv1.WatchResponse) bool { return event.GetSnapshotEnd() != nil })
	w.wire.next(t)
	sendTo(fresh, "fifth")
	taken(later, fresh, "fifth", agentv1.NoticeKind_NOTICE_KIND_QUEUED)
}

// TestTheModelHearsWhatTheUserHadHeard verifies that a reply the user cut after its second sentence tells the model exactly those two
// sentences, sent by a client with SendRequest.heard and by voice mode with Utterance.Heard, and that the note comes off again whole.
func TestTheModelHearsWhatTheUserHadHeard(t *testing.T) {
	w := newWindowRig(t)
	heard := "The build passed on Linux. The Windows job is still running."
	want := "[Note: the user interrupted your previous spoken reply before it finished. They had heard this much of it: “" + heard +
		"”]\n\nStop, check macOS first."
	if _, err := w.remoteClient(windowA).Send(t.Context(), &agentv1.SendRequest{Profile: "default", SessionId: w.id, Interrupted: true,
		Heard: heard, Text: "Stop, check macOS first."}); err != nil {
		t.Fatal(err)
	}
	if got := w.wire.next(t); !strings.HasPrefix(got, want) {
		t.Fatalf("the model was told %q, want %q", got, want)
	}
	if rest, cut := cutBarge(want); !cut || rest != "Stop, check macOS first." {
		t.Errorf("cutBarge = %q, %v, want the words the user said", rest, cut)
	}
	if rest, cut := cutBarge(speechInterrupted + "\n\nplain"); !cut || rest != "plain" {
		t.Errorf("cutBarge of the note without heard words = %q, %v", rest, cut)
	}
	waitIdle(t, w.run(t))
	spoken := speech.Utterance{Text: "And Linux again.", Interrupted: true, Heard: heard}
	if err := w.a.Voicing().Converse(t.Context(), w.id, spoken); err != nil {
		t.Fatal(err)
	}
	if got, want := w.wire.next(t), bargeNote(heard)+"\n\nAnd Linux again."; !strings.HasPrefix(got, want) {
		t.Fatalf("voice mode told the model %q, want %q", got, want)
	}
	// The stored message keeps the words the user said, without the note.
	waitIdle(t, w.run(t))
	history, err := w.a.History(t.Context(), w.id)
	if err != nil || !strings.Contains(history, "1. Stop, check macOS first.") || strings.Contains(history, "[Note:") {
		t.Errorf("History = %q, %v, want the words without the note", history, err)
	}
}

// TestAFirstMessageStartsItsSession verifies that a send with no session ID makes the session it starts through the session service
// and answers with its ID, so the first message of a session is one call, and that the same send again finds that session.
func TestAFirstMessageStartsItsSession(t *testing.T) {
	w := newWindowRig(t)
	dir := t.TempDir()
	first := &agentv1.SendRequest{Profile: "default", Text: "hello there", RequestId: "first-send",
		Start: &agentv1.NewSession{Directory: dir, Title: "Fresh start"}}
	sent, err := w.remoteClient(windowA).Send(t.Context(), first)
	if err != nil {
		t.Fatal(err)
	}
	again, err := w.remoteClient(windowA).Send(t.Context(), first)
	if err != nil || again.GetSessionId() != sent.GetSessionId() {
		t.Fatalf("the same send again answered %q, %v, want the session the first one made, %q", again.GetSessionId(), err,
			sent.GetSessionId())
	}
	if sent.GetSessionId() == "" || sent.GetSessionId() == w.id || sent.GetProfile() != "default" {
		t.Fatalf("Send answered session %q in %q, want a new session of default", sent.GetSessionId(), sent.GetProfile())
	}
	made, err := w.store.Get(t.Context(), sent.GetSessionId())
	if err != nil {
		t.Fatal(err)
	}
	if made.GetTitle() != "Fresh start" || made.GetDirectory() != dir {
		t.Errorf("the new session is %q in %q, want %q in %q", made.GetTitle(), made.GetDirectory(), "Fresh start", dir)
	}
	if got := w.wire.next(t); !strings.HasPrefix(got, "hello there") {
		t.Errorf("the model was asked %q, want the first message", got)
	}
}

// TestDepartingLeavesWhatTheWindowWrote verifies that Parting describes the session a window wrote to with what it did there, that
// Visit sums the session up, and that Depart leaves it and forgets it.
func TestDepartingLeavesWhatTheWindowWrote(t *testing.T) {
	w := newWindowRig(t)
	w.windows.setLive(windowA, true)
	replied(t, w, windowA, "write the notes")
	client := w.remoteClient(windowA)
	visit, err := client.Visit(t.Context(), &agentv1.VisitRequest{Profile: "default", SessionId: w.id})
	if err != nil {
		t.Fatal(err)
	}
	if visit.GetMessages() < 2 || visit.GetFromYou() != 1 || visit.GetResume() != "/resume "+w.id || len(visit.GetLines()) == 0 {
		t.Errorf("Visit = %v, want the message and its reply, one from you, the resume line and the summary lines", visit)
	}
	parting, err := client.Parting(t.Context(), &agentv1.PartingRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(parting.GetSessions()) != 1 || parting.GetSessions()[0].GetSessionId() != w.id || parting.GetSessions()[0].GetVisit() == nil {
		t.Fatalf("Parting = %v, want the session the window wrote to with its visit", parting)
	}
	departed, err := client.Depart(t.Context(), &agentv1.DepartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(departed.GetSessions()) != 1 || departed.GetSessions()[0].GetSessionId() != w.id {
		t.Fatalf("Depart = %v, want the session the window wrote to", departed)
	}
	if left := w.a.touchedBy(windowA); len(left) != 0 {
		t.Errorf("the window still counts %v as written to after it departed", left)
	}
}

// TestChatSaysWhetherANewSessionCanAnswer verifies the readiness and the efforts Chat gives for a new session of a profile, and the
// sentence it gives when the default provider is gone.
func TestChatSaysWhetherANewSessionCanAnswer(t *testing.T) {
	w := newWindowRig(t)
	client := w.remoteClient(windowA)
	chat, err := client.Chat(t.Context(), &agentv1.ChatRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if !chat.GetReady() || chat.GetUnready() != "" {
		t.Errorf("Chat = ready %v (%q), want ready", chat.GetReady(), chat.GetUnready())
	}
	if efforts := chat.GetEfforts(); chat.GetNoneAllowed() != (len(efforts) > 0 && efforts[0] == "none") {
		t.Errorf("Chat efforts = %v with none allowed %v, want a list that opens with none exactly when it is allowed", efforts,
			chat.GetNoneAllowed())
	}
	gone := w.cfg.In("default").With(&config.Layer{Values: map[string]any{agentconfig.Provider: "gone"}})
	ready, unready, named := w.a.readiness(gone, provider.Instance{}, provider.Route{}, errors.New("No route."))
	if ready || !strings.Contains(unready, "missing") || named != "gone" {
		t.Errorf("readiness with a missing default provider = %v %q %q, want unready because it is missing", ready, unready, named)
	}
}

// TestReadinessThatFlipsIsSignalled verifies that a profile whose readiness a client asked about raises the readiness change once it
// flips, and not while it stays the same.
func TestReadinessThatFlipsIsSignalled(t *testing.T) {
	w := newWindowRig(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	changes := make(chan *agentv1.Change, 16)
	go w.a.FollowChanges(ctx, "default", []string{changedReadiness}, func(change *agentv1.Change) error {
		changes <- change
		return nil
	})
	<-changes
	if _, err := w.remoteClient(windowA).Chat(ctx, &agentv1.ChatRequest{Profile: "default"}); err != nil {
		t.Fatal(err)
	}
	w.a.readyFor("default", true)
	select {
	case change := <-changes:
		t.Fatalf("readiness that stayed the same raised %v", change)
	case <-time.After(200 * time.Millisecond):
	}
	w.a.readyFor("default", false)
	select {
	case change := <-changes:
		if change.GetTopic() != changedReadiness || change.GetProfile() != "default" {
			t.Errorf("the change raised = %v, want readiness of default", change)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("readiness that flipped raised nothing")
	}
}

// streamingWindows says which windows hold a stream to the server right now.
type streamingWindows struct {
	*fakeWindows
	streaming map[string]bool
}

func (s *streamingWindows) Streaming(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streaming[id]
}

// TestAClosedViewReleasesItsRun verifies that a window that closes its last view of an idle session while it stays connected
// releases the session's run at once, and that a window that lost its connection keeps it for its reconnect grace.
func TestAClosedViewReleasesItsRun(t *testing.T) {
	w := newWindowRig(t)
	w.windows.setLive(windowA, true)
	streaming := &streamingWindows{fakeWindows: w.windows, streaming: map[string]bool{}}
	w.a.mu.Lock()
	w.a.life.windows = streaming
	w.a.mu.Unlock()
	w.run(t)
	view := func() {
		events, stop := watched(t, w.a, w.id, windowA)
		awaited(t, events, "the end of the snapshot", func(event *agentv1.WatchResponse) bool { return event.GetSnapshotEnd() != nil })
		stop()
	}
	view()
	// Past the grace after which a closed view releases the run, so a kept run here was kept for the lost connection.
	time.Sleep(closedViewGrace + 300*time.Millisecond)
	if w.a.here(w.id) == nil {
		t.Fatal("the run of a window that lost its connection was released before its reconnect grace")
	}
	streaming.mu.Lock()
	streaming.streaming[windowA] = true
	streaming.mu.Unlock()
	view()
	// Well within sessions.kept_after_window_s, so only the closed view can have released it.
	for deadline := time.Now().Add(3 * time.Second); w.a.here(w.id) != nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the run of a session whose last view closed was never released")
		}
	}
}

// TestRewindAndHistoryNumberTheMessages verifies /history numbering, what /rewind N says, a rewind that sends new text, and the
// refusal of a number out of range.
func TestRewindAndHistoryNumberTheMessages(t *testing.T) {
	w := newWindowRig(t)
	replied(t, w, windowA, "first try")
	history, err := w.a.History(t.Context(), w.id)
	if err != nil || !strings.Contains(history, "1. first try") {
		t.Fatalf("History = %q, %v, want the message numbered 1", history, err)
	}
	said, _, err := w.a.Rewind(t.Context(), w.id, "1")
	if err != nil || !strings.Contains(said, "“first try”") {
		t.Fatalf("Rewind 1 = %q, %v, want what message 1 holds", said, err)
	}
	if _, _, err := w.a.Rewind(t.Context(), w.id, "4"); err == nil || !strings.Contains(err.Error(), "from 1 to 1") {
		t.Errorf("Rewind 4 err = %v, want the range of messages", err)
	}
	if _, _, err := w.a.Rewind(t.Context(), w.id, "1 second try"); err != nil {
		t.Fatal(err)
	}
	if got := w.wire.next(t); !strings.HasPrefix(got, "second try") {
		t.Errorf("after the rewind the model was asked %q, want the new text", got)
	}
}

// TestReplayDiffComparesTwoReplies verifies that two saved fan-outs compare measure by measure, by their places counted back from the
// last reply.
func TestReplayDiffComparesTwoReplies(t *testing.T) {
	w := newWindowRig(t)
	older := &agentv1.SpawnTree{Finished: timestamppb.New(time.Now().Add(-time.Hour)), Subagents: []*agentv1.Subagent{{Id: "a",
		Status: "completed", ToolCount: 2}}}
	newer := &agentv1.SpawnTree{Finished: timestamppb.Now(), Subagents: []*agentv1.Subagent{{Id: "a", Status: "completed", ToolCount: 5},
		{Id: "b", ParentId: "a", Status: "failed", ToolCount: 1}}}
	if _, err := w.a.saveTreeIn("default", w.id, older); err != nil {
		t.Fatal(err)
	}
	if _, err := w.a.saveTreeIn("default", w.id, newer); err != nil {
		t.Fatal(err)
	}
	compared, err := w.remoteClient(windowA).CompareTrees(t.Context(), &agentv1.CompareTreesRequest{Profile: "default", SessionId: w.id,
		Baseline: "2", Candidate: "1"})
	if err != nil {
		t.Fatal(err)
	}
	measured := map[string]float64{}
	for _, metric := range compared.GetMetrics() {
		measured[metric.GetName()] = metric.GetChange()
	}
	if measured["subagents"] != 1 || measured["tool_calls"] != 4 || measured["depth"] != 1 {
		t.Errorf("CompareTrees changes = %v, want one more subagent, four more tool calls and one level deeper", measured)
	}
	if said, err := w.a.ReplayDiff(t.Context(), w.id, "2 1"); err != nil || !strings.Contains(said, "Tool calls: 2, then 6 (+4)") {
		t.Errorf("ReplayDiff = %q, %v, want the measures side by side", said, err)
	}
}

// TestOnlyTheHolderSizesTheSession verifies that Resize is taken only from the window holding the session, and from the window that
// took it over after that.
func TestOnlyTheHolderSizesTheSession(t *testing.T) {
	w := newWindowRig(t)
	w.windows.setLive(windowA, true)
	w.windows.setLive(windowB, true)
	r := w.run(t)
	r.mu.Lock()
	r.holder = windowA
	r.mu.Unlock()
	resize := func(window string) error {
		_, err := w.remoteClient(window).Resize(t.Context(), &agentv1.ResizeRequest{Profile: "default", SessionId: w.id, Columns: 100, Rows: 30})
		return err
	}
	if err := resize(windowA); err != nil {
		t.Fatalf("the holder's Resize = %v", err)
	}
	if err := resize(windowB); connect.CodeOf(err) != connect.CodeFailedPrecondition && connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("Resize from a window that does not hold the session = %v, want it refused", err)
	}
	r.mu.Lock()
	r.holder = windowB
	r.mu.Unlock()
	if err := resize(windowB); err != nil {
		t.Errorf("Resize from the window that took the session over = %v", err)
	}
}

// TestASessionlessCommandRunsWithoutASession verifies that Command runs a command that declares it needs no session with no session
// ID at all.
func TestASessionlessCommandRunsWithoutASession(t *testing.T) {
	w := newWindowRig(t)
	w.a.slash.Register(slash.Commands{{Name: "where", Sessionless: true, ReadOnly: true, Run: func(context.Context, *slash.Call) (string,
		error) {
		return "here", nil
	}}})
	ran, err := w.remoteClient(windowA).Command(t.Context(), &agentv1.CommandRequest{Profile: "default", Line: "/where"})
	if err != nil {
		t.Fatal(err)
	}
	if ran.GetOutcome() != "ran" || ran.GetOutput() != "here" {
		t.Errorf("Command /where = %s %q, want it ran and said here", ran.GetOutcome(), ran.GetOutput())
	}
}
