package voice

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/lotekrelay/icebath/v2/pkg/vad"
)

// fakeAgent is a session runner that records what voice mode sends and replays the replies a test gives it.
type fakeAgent struct {
	mu      sync.Mutex
	said    []speech.Utterance
	started int
	replies chan speech.Reply
	sent    chan speech.Utterance
}

func (*fakeAgent) Voices(*config.Config) []speech.Voice           { return nil }
func (*fakeAgent) Recognizers(*config.Config) []speech.Recognizer { return nil }
func (*fakeAgent) Engines(*config.Config) []speech.Engine         { return nil }

func (a *fakeAgent) Start(context.Context, *config.Config, string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.started++
	return "session-1", nil
}

func (a *fakeAgent) Follow(context.Context, string) (<-chan speech.Reply, error) {
	return a.replies, nil
}

func (a *fakeAgent) Converse(_ context.Context, _ string, said speech.Utterance) error {
	a.mu.Lock()
	a.said = append(a.said, said)
	a.mu.Unlock()
	a.sent <- said
	return nil
}

// conversing opens a push-to-talk conversation that reads nothing aloud, with a recognizer that hears whatever heard returns.
func conversing(t *testing.T, heard func() string) (*Conversation, *Stream, *fakeAgent) {
	t.Helper()
	sp, cfg := testVoiceSpeech(t)
	agent := &fakeAgent{replies: make(chan speech.Reply, 16), sent: make(chan speech.Utterance, 4)}
	sp.Register(agent)
	sp.Register(speech.Services{Recognizing: []speech.Recognizer{{Name: "ear", Title: "Ear", Local: true, Rank: 1,
		Transcribe: func(context.Context, *speech.Job, string, speech.Hints) speech.Transcript {
			return speech.Recognizer{Name: "ear"}.Heard(heard())
		}}}})
	speak := false
	c, stream, err := Open(Options{Speech: sp, Registry: NewRegistry(), Config: cfg, Surface: "desktop",
		Start: &speechv1.VoiceStart{Trigger: speechv1.Trigger_TRIGGER_PUSH, Speak: &speak}})
	if err != nil {
		t.Fatalf("Open() = %v", err)
	}
	t.Cleanup(c.Stop)
	return c, stream, agent
}

// says feeds frames of 16-bit PCM at level, count of them.
func says(c *Conversation, level int16, count int) {
	frame := make([]int16, vad.Frame)
	for i := range frame {
		frame[i] = level
	}
	for range count {
		c.Take(&speechv1.DuplexRequest{Part: &speechv1.DuplexRequest_Audio{Audio: vad.Bytes(frame)}})
	}
}

// expect reads events until want returns true for one, and fails after a few seconds.
func expect(t *testing.T, stream *Stream, what string, want func(*speechv1.DuplexEvent) bool) *speechv1.DuplexEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		e, ok := stream.Next(ctx)
		if !ok {
			t.Fatalf("the stream ended before %s", what)
		}
		if want(e) {
			return e
		}
	}
}

// stage reports whether an event moves the conversation to stage.
func stage(stage speechv1.VoiceStage) func(*speechv1.DuplexEvent) bool {
	return func(e *speechv1.DuplexEvent) bool { return e.GetState().GetStage() == stage }
}

func begin(c *Conversation) {
	c.Take(&speechv1.DuplexRequest{Part: &speechv1.DuplexRequest_Control{Control: &speechv1.Control{Kind: speechv1.ControlKind_CONTROL_KIND_BEGIN}}})
}

func TestConversationHearsSubmitsAndListensAgain(t *testing.T) {
	c, stream, agent := conversing(t, func() string { return "hello there" })
	ready := expect(t, stream, "the ready event", func(e *speechv1.DuplexEvent) bool { return e.GetReady() != nil }).GetReady()
	if ready.GetTrigger() != speechv1.Trigger_TRIGGER_PUSH || ready.GetSpeak() || ready.GetEndpointing().GetSilenceThreshold() != 200 {
		t.Fatalf("ready = %+v, want push to talk, nothing read aloud and the default threshold", ready)
	}
	expect(t, stream, "the idle stage", stage(speechv1.VoiceStage_VOICE_STAGE_IDLE))
	begin(c)
	expect(t, stream, "listening", stage(speechv1.VoiceStage_VOICE_STAGE_LISTENING))
	says(c, 1000, 20)
	expect(t, stream, "hearing", stage(speechv1.VoiceStage_VOICE_STAGE_HEARING))
	says(c, 0, 110)
	expect(t, stream, "transcribing", stage(speechv1.VoiceStage_VOICE_STAGE_TRANSCRIBING))
	heard := expect(t, stream, "the transcript", func(e *speechv1.DuplexEvent) bool { return e.GetTranscribed() != nil }).GetTranscribed()
	if heard.GetText() != "hello there" || heard.GetPeak() != 1000 {
		t.Fatalf("transcribed = %+v, want the recognizer's words and the peak level", heard)
	}
	select {
	case said := <-agent.sent:
		if said.Text != "hello there" || said.Surface != "desktop" || said.Interrupted {
			t.Fatalf("sent %+v, want the words from the desktop client", said)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("nothing reached the session")
	}
	submitted := expect(t, stream, "the submission", func(e *speechv1.DuplexEvent) bool { return e.GetSubmitted() != nil }).GetSubmitted()
	if submitted.GetSessionId() != "session-1" || !submitted.GetNewSession() {
		t.Fatalf("submitted = %+v, want a new session-1", submitted)
	}
	agent.replies <- speech.Reply{Busy: true}
	agent.replies <- speech.Reply{Delta: "Hi."}
	agent.replies <- speech.Reply{Idle: true}
	delta := expect(t, stream, "the reply text", func(e *speechv1.DuplexEvent) bool { return e.GetReply().GetDelta() != "" }).GetReply()
	if delta.GetDelta() != "Hi." || delta.GetReply() != 1 {
		t.Fatalf("reply = %+v, want the first reply's text", delta)
	}
	expect(t, stream, "the end of the reply", func(e *speechv1.DuplexEvent) bool { return e.GetReply().GetDone() })
	expect(t, stream, "idle again", stage(speechv1.VoiceStage_VOICE_STAGE_IDLE))
	if c.Session() != "session-1" {
		t.Fatalf("Session() = %q, want session-1", c.Session())
	}
}

func TestConversationEndsOnAStopPhrase(t *testing.T) {
	c, stream, agent := conversing(t, func() string { return "Stop." })
	begin(c)
	says(c, 1000, 20)
	says(c, 0, 110)
	heard := expect(t, stream, "the transcript", func(e *speechv1.DuplexEvent) bool { return e.GetTranscribed() != nil }).GetTranscribed()
	if !heard.GetStopPhrase() {
		t.Fatalf("transcribed = %+v, want a stop phrase", heard)
	}
	ended := expect(t, stream, "the end", func(e *speechv1.DuplexEvent) bool { return e.GetEnded() != nil }).GetEnded()
	if ended.GetReason() != speechv1.EndReason_END_REASON_STOP_PHRASE || ended.GetSaid() != "Stop." {
		t.Fatalf("ended = %+v, want the stop phrase", ended)
	}
	if len(agent.sent) != 0 {
		t.Fatal("a stop phrase reached the session")
	}
}

func TestConversationEndsAfterSilentRecordings(t *testing.T) {
	c, stream, _ := conversing(t, func() string { return "unheard" })
	for try := range 3 {
		begin(c)
		// Fifteen seconds without speech end the capture, which is too quiet to transcribe.
		says(c, 0, 501)
		discarded := expect(t, stream, "a discarded recording", func(e *speechv1.DuplexEvent) bool { return e.GetTranscribed() != nil })
		if !discarded.GetTranscribed().GetDiscarded() {
			t.Fatalf("recording %d = %+v, want it discarded", try, discarded)
		}
	}
	ended := expect(t, stream, "the end", func(e *speechv1.DuplexEvent) bool { return e.GetEnded() != nil }).GetEnded()
	if ended.GetReason() != speechv1.EndReason_END_REASON_SILENT {
		t.Fatalf("ended = %+v, want silence", ended)
	}
}

func TestHeardSoFarTakesAClientThatReportsPlaybackAtItsWord(t *testing.T) {
	// Ten seconds ago the server sent two sentences, so by its own reckoning both played to their ends.
	begun := time.Now().Add(-10 * time.Second)
	sent := func(acked bool) *Conversation {
		return &Conversation{acked: acked, sentences: map[int]*sentence{
			0: {index: 0, text: "One two three.", words: 3, length: time.Second, complete: true, begin: begun, finish: begun.Add(time.Second)},
			1: {index: 1, text: "Four five six seven.", words: 4, length: 2 * time.Second, complete: true, begin: begun.Add(time.Second),
				finish: begun.Add(3 * time.Second)},
		}}
	}
	for _, c := range []struct {
		name     string
		acked    bool
		report   func(*Conversation)
		sentence int
		playedMS int64
		heard    string
		current  int
		played   time.Duration
	}{
		{name: "a client that reports nothing is reckoned", sentence: -1, playedMS: -1, heard: "One two three. Four five six seven.", current: -1},
		{name: "a reporting client that told the first sentence done", acked: true, sentence: -1, playedMS: -1,
			report: func(c *Conversation) { c.sentences[0].done = true }, heard: "One two three.", current: -1},
		{name: "a reporting client that told half of the second sentence", acked: true, sentence: -1, playedMS: -1,
			report: func(c *Conversation) { c.sentences[0].done, c.sentences[1].played = true, time.Second },
			heard:  "One two three. Four five", current: 1, played: time.Second},
		{name: "a reporting client that told nothing yet", acked: true, sentence: -1, playedMS: -1, heard: "", current: -1},
		{name: "a client's own interruption report", acked: true, sentence: 1, playedMS: 500, heard: "One two three. Four", current: 1,
			played: 500 * time.Millisecond},
	} {
		conversation := sent(c.acked)
		if c.report != nil {
			c.report(conversation)
		}
		heard, current, played := conversation.heardSoFar(c.sentence, c.playedMS)
		if heard != c.heard || current != c.current || played != c.played {
			t.Errorf("%s: heard %q in sentence %d after %v, want %q in sentence %d after %v", c.name, heard, current, played, c.heard,
				c.current, c.played)
		}
	}
}

func TestConversationTakesAClientThatSaysItReportsPlaybackAtItsWord(t *testing.T) {
	sp, cfg := testVoiceSpeech(t)
	sp.Register(&fakeAgent{replies: make(chan speech.Reply, 1), sent: make(chan speech.Utterance, 1)})
	for _, reports := range []bool{false, true} {
		speak := false
		c, _, err := Open(Options{Speech: sp, Registry: NewRegistry(), Config: cfg, Surface: "desktop",
			Start: &speechv1.VoiceStart{Trigger: speechv1.Trigger_TRIGGER_PUSH, Speak: &speak, ReportsPlayback: reports}})
		if err != nil {
			t.Fatalf("Open() = %v", err)
		}
		c.mu.Lock()
		acked := c.acked
		c.mu.Unlock()
		c.Stop()
		if acked != reports {
			t.Errorf("a conversation opened with reports_playback %t takes the client's reports alone: %t", reports, acked)
		}
	}
}

func TestConversationTypedStopPhraseAndPushOrder(t *testing.T) {
	c, stream, _ := conversing(t, func() string { return "" })
	expect(t, stream, "the idle stage", stage(speechv1.VoiceStage_VOICE_STAGE_IDLE))
	ctx := context.Background()
	done := make(chan speechv1.PushRefusal, 1)
	// The second push waits for the first, which comes later.
	go func() {
		done <- c.Push(ctx, 2, &speechv1.DuplexRequest{Part: &speechv1.DuplexRequest_Control{Control: &speechv1.Control{
			Kind: speechv1.ControlKind_CONTROL_KIND_CANCEL}}})
	}()
	time.Sleep(50 * time.Millisecond)
	if refused := c.Push(ctx, 1, &speechv1.DuplexRequest{Part: &speechv1.DuplexRequest_Control{Control: &speechv1.Control{
		Kind: speechv1.ControlKind_CONTROL_KIND_BEGIN}}}); refused != speechv1.PushRefusal_PUSH_REFUSAL_UNSPECIFIED {
		t.Fatalf("push 1 = %s", refused)
	}
	if refused := <-done; refused != speechv1.PushRefusal_PUSH_REFUSAL_UNSPECIFIED {
		t.Fatalf("push 2 = %s", refused)
	}
	if refused := c.Push(ctx, 1, &speechv1.DuplexRequest{}); refused != speechv1.PushRefusal_PUSH_REFUSAL_OUT_OF_ORDER {
		t.Fatalf("a repeated push = %s, want out of order", refused)
	}
	expect(t, stream, "listening", stage(speechv1.VoiceStage_VOICE_STAGE_LISTENING))
	expect(t, stream, "idle after the cancel", stage(speechv1.VoiceStage_VOICE_STAGE_IDLE))
	if stop, stopped := c.StopPhrase("hello"); stop || stopped {
		t.Fatal("typed words that are no stop phrase stopped the conversation")
	}
	if stop, stopped := c.StopPhrase(" STOP! "); !stop || !stopped {
		t.Fatal("a typed stop phrase did not stop the conversation")
	}
	if refused := c.Take(&speechv1.DuplexRequest{}); refused != speechv1.PushRefusal_PUSH_REFUSAL_ENDED {
		t.Fatalf("Take after the end = %s, want ended", refused)
	}
}
