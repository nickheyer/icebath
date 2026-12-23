package server

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
)

// sentOnce verifies that a request sent twice with the same request ID takes effect once and gets the first answer the second time, and
// that the same request with another request ID, and with none, takes effect again. undo puts back what a request that took effect
// changed, so every request that runs takes effect again and one answered from its receipt leaves what undo put back. effects counts
// what the requests did, or tells whether the change they make is in place.
func sentOnce[T proto.Message](t *testing.T, what string, send func(id string) (T, error), effects func() int, undo func()) {
	t.Helper()
	before := effects()
	first, err := send("request-a")
	if err != nil {
		t.Fatalf("%s: the first request = %v", what, err)
	}
	if effects() == before {
		t.Fatalf("%s: the first request took no effect", what)
	}
	undo()
	held := effects()
	again, err := send("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", what, again, err, first)
	}
	if effects() != held {
		t.Fatalf("%s: the request sent again with its request ID took effect again", what)
	}
	for _, id := range []string{"request-b", ""} {
		held := effects()
		if _, err := send(id); err != nil {
			t.Fatalf("%s: the request with request ID %q = %v, want it run again", what, id, err)
		}
		if effects() == held {
			t.Fatalf("%s: the request with request ID %q took no effect, want it run again", what, id)
		}
		undo()
	}
}

// quietAgent is a session runner for voice mode that never answers.
type quietAgent struct{}

func (quietAgent) Voices(*config.Config) []speech.Voice           { return nil }
func (quietAgent) Recognizers(*config.Config) []speech.Recognizer { return nil }
func (quietAgent) Engines(*config.Config) []speech.Engine         { return nil }

func (quietAgent) Start(context.Context, *config.Config, string) (string, error) {
	return "session-1", nil
}

func (quietAgent) Follow(context.Context, string) (<-chan speech.Reply, error) {
	return make(chan speech.Reply), nil
}

func (quietAgent) Converse(context.Context, string, speech.Utterance) error { return nil }

// TestTranscribeAnswersARepeatOnce verifies that a recording sent again with the same request ID gets the first transcript without being
// transcribed again, and that another request ID and none transcribe it again.
func TestTranscribeAnswersARepeatOnce(t *testing.T) {
	srv, cfg, sp, _ := newTestService(t)
	var heard atomic.Int32
	sp.Register(speech.Services{Recognizing: []speech.Recognizer{{Name: "counter", Title: "Counter", Local: true, Rank: 1,
		Transcribe: func(context.Context, *speech.Job, string, speech.Hints) speech.Transcript {
			return speech.Recognizer{Name: "counter"}.Heard("note " + strconv.Itoa(int(heard.Add(1))))
		}}}})
	if err := cfg.Set(speechconfig.STTProvider, "counter"); err != nil {
		t.Fatal(err)
	}
	recording := speech.WAV(make([]byte, speech.LiveRate/5), speech.LiveRate, 1, 2)
	sentOnce(t, "Transcribe", func(id string) (*speechv1.Transcript, error) {
		return srv.Transcribe(t.Context(), &speechv1.TranscribeRequest{Profile: profile.Default, Audio: recording, Format: "wav", RequestId: id})
	}, func() int { return int(heard.Load()) }, func() {})
}

// TestConverseAnswersARepeatOnce verifies that a WebRTC offer sent again with the same request ID gets the answer of the live voice
// session the first one opened without opening another, and that another request ID and none open one again.
func TestConverseAnswersARepeatOnce(t *testing.T) {
	srv, cfg, sp, _ := newTestService(t)
	var opened atomic.Int32
	sp.Register(speech.Services{Talking: []speech.Talker{{Name: "counted", Title: "Counted Voice",
		Open: func(context.Context, *speech.Job, speech.Offer) (speech.Answer, error) {
			n := strconv.Itoa(int(opened.Add(1)))
			return speech.Answer{Session: "session-" + n, SDP: "answer-" + n}, nil
		}}}})
	if err := cfg.Set(speechconfig.LiveService, "counted"); err != nil {
		t.Fatal(err)
	}
	sentOnce(t, "Converse", func(id string) (*speechv1.ConverseReply, error) {
		return srv.Converse(t.Context(), &speechv1.ConverseRequest{Profile: profile.Default, Sdp: "offer\n", RequestId: id})
	}, func() int { return int(opened.Load()) }, func() {})
}

// TestProgramChangesAnswerARepeatOnce verifies, for adding, renaming and removing a custom program, that a request sent again with the
// same request ID gets the first answer and changes nothing again, and that another request ID and none act again.
func TestProgramChangesAnswerARepeatOnce(t *testing.T) {
	srv, cfg, sp, _ := newTestService(t)
	ctx := t.Context()
	programs := sp.SpeechPrograms()
	const command = "echo {input_path} > {output_path}"
	// must fails the test when a step that sets up a check was refused.
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// has reports 1 while the custom voice program name exists, and 0 otherwise.
	has := func(name string) func() int {
		return func() int {
			if programs.Key(cfg, name) != "" {
				return 1
			}
			return 0
		}
	}
	// add and remove add and remove the custom voice program name without a request ID.
	add := func(name string) func() {
		return func() {
			_, err := srv.AddProgram(ctx, &speechv1.AddProgramRequest{Profile: profile.Default, Kind: speechv1.Kind_KIND_VOICE, Name: name,
				Command: command})
			must(err)
		}
	}
	remove := func(name string) func() {
		return func() {
			_, err := srv.RemoveProgram(ctx, &speechv1.RemoveProgramRequest{Profile: profile.Default, Kind: speechv1.Kind_KIND_VOICE, Name: name})
			must(err)
		}
	}

	sentOnce(t, "AddProgram", func(id string) (*speechv1.ProgramReply, error) {
		return srv.AddProgram(ctx, &speechv1.AddProgramRequest{Profile: profile.Default, Kind: speechv1.Kind_KIND_VOICE, Name: "added-voice",
			Command: command, RequestId: id})
	}, has("added-voice"), remove("added-voice"))

	add("kept-voice")()
	sentOnce(t, "RemoveProgram", func(id string) (*speechv1.ProgramReply, error) {
		return srv.RemoveProgram(ctx, &speechv1.RemoveProgramRequest{Profile: profile.Default, Kind: speechv1.Kind_KIND_VOICE, Name: "kept-voice",
			RequestId: id})
	}, func() int { return 1 - has("kept-voice")() }, add("kept-voice"))

	add("old-voice")()
	sentOnce(t, "ChangeProgram", func(id string) (*speechv1.ProgramReply, error) {
		return srv.ChangeProgram(ctx, &speechv1.ChangeProgramRequest{Profile: profile.Default, Kind: speechv1.Kind_KIND_VOICE, Name: "old-voice",
			Rename: "new-voice", RequestId: id})
	}, has("new-voice"), func() {
		_, err := srv.ChangeProgram(ctx, &speechv1.ChangeProgramRequest{Profile: profile.Default, Kind: speechv1.Kind_KIND_VOICE, Name: "new-voice",
			Rename: "old-voice"})
		must(err)
	})
}

// TestDisarmAnswersARepeatOnce verifies that a Disarm that also turns the wake word off, sent again with the same request ID, gets the
// first answer and leaves the setting as it finds it, and that another request ID and none turn it off again.
func TestDisarmAnswersARepeatOnce(t *testing.T) {
	srv, cfg, _, _ := newTestService(t)
	enable := func() {
		t.Helper()
		if err := cfg.Set(speechconfig.WakeEnabled, true); err != nil {
			t.Fatal(err)
		}
	}
	enable()
	sentOnce(t, "Disarm", func(id string) (*speechv1.WakeReply, error) {
		return srv.Disarm(t.Context(), &speechv1.DisarmRequest{Holder: "holder-a", Profile: profile.Default, Persist: true, RequestId: id})
	}, func() int {
		if cfg.GetBool(speechconfig.WakeEnabled) {
			return 0
		}
		return 1
	}, enable)
}

// TestStopPhraseAnswersARepeatOnce verifies that a typed stop phrase sent again with the same request ID gets the answer that stopped the
// conversation, and that another request ID and none are answered for a conversation that already stopped.
func TestStopPhraseAnswersARepeatOnce(t *testing.T) {
	srv, cfg, sp, _ := newTestService(t)
	sp.Register(quietAgent{})
	speak := false
	c, _, err := srv.voice.Open(t.Context(), cfg, &speechv1.VoiceStart{Trigger: speechv1.Trigger_TRIGGER_PUSH, Speak: &speak}, "desktop", true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Stop)
	voices := &voiceService{config: cfg, voice: srv.voice}
	stopping := func(id string) (*speechv1.StopPhraseReply, error) {
		return voices.StopPhrase(t.Context(), &speechv1.StopPhraseRequest{Conversation: c.ID(), Text: "stop", RequestId: id})
	}
	first, err := stopping("request-a")
	if err != nil || !first.GetStop() || !first.GetStopped() {
		t.Fatalf("the first StopPhrase = (%v, %v), want the conversation stopped", first, err)
	}
	again, err := stopping("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("StopPhrase sent again with its request ID = (%v, %v), want the first answer %v", again, err, first)
	}
	for _, id := range []string{"request-b", ""} {
		if answer, err := stopping(id); err == nil && answer.GetStopped() {
			t.Errorf("StopPhrase with request ID %q = %v, want it run again for the conversation that already stopped", id, answer)
		}
	}
}

// TestStopHereAnswersARepeatOnce verifies that a StopHere that also turns voice mode here off in settings, sent again with the same
// request ID, gets the first answer and leaves the setting as it finds it, and that another request ID and none turn it off again.
func TestStopHereAnswersARepeatOnce(t *testing.T) {
	srv, cfg, _, _ := newTestService(t)
	voices := &voiceService{config: cfg, voice: srv.voice}
	enable := func() {
		t.Helper()
		if err := cfg.Set(speechconfig.HereEnabled, true); err != nil {
			t.Fatal(err)
		}
	}
	enable()
	sentOnce(t, "StopHere", func(id string) (*speechv1.HereState, error) {
		return voices.StopHere(t.Context(), &speechv1.HereStopRequest{Persist: true, RequestId: id})
	}, func() int {
		if cfg.GetBool(speechconfig.HereEnabled) {
			return 0
		}
		return 1
	}, enable)
}

// TestStartHereAnswersARepeatOnce verifies that a StartHere sent again with the request ID of a start that ran gets that start's answer
// without starting voice mode here again, and that another request ID and none try to start it again. No microphone is taken for granted,
// so the start that ran is the one planted under the request ID, and the others are asked of a microphone no computer has.
func TestStartHereAnswersARepeatOnce(t *testing.T) {
	srv, cfg, _, _ := newTestService(t)
	voices := &voiceService{config: cfg, voice: srv.voice}
	planted, err := voices.startedHere.Once(t.Context(), cfg.Profile(), "request-a", func() (*speechv1.HereState, error) {
		return &speechv1.HereState{Running: true, Profile: cfg.Profile(), Conversation: "planted"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	starting := func(id string) (*speechv1.HereState, error) {
		return voices.StartHere(t.Context(), &speechv1.HereStartRequest{InputDevice: "icebath test microphone that no computer has", RequestId: id})
	}
	again, err := starting("request-a")
	if err != nil || !proto.Equal(planted, again) {
		t.Errorf("StartHere sent again with its request ID = (%v, %v), want the first answer %v", again, err, planted)
	}
	for _, id := range []string{"request-b", ""} {
		if state, err := starting(id); err == nil {
			t.Errorf("StartHere with request ID %q = %v, want it run again and refused for its missing microphone", id, state)
		}
	}
}
