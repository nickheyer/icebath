package doctor

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/internal/speech/voice"
	"github.com/lotekrelay/icebath/v2/pkg/audio"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// sentence is the test phrase synthesized and transcribed during the live round-trip check.
const sentence = "The quick brown fox jumps over the lazy dog."

type checks struct {
	speech *speech.Speech
	// mode runs voice mode on this computer, which the speech.here check reports and starts
	mode *voice.Voice
}

// Register adds voice, recognizer, live voice, wake word, sound system, voice mode on this computer, and live round-trip checks.
func Register(host *doctor.Doctor, sp *speech.Speech, vo *voice.Voice) {
	host.Register(checks{speech: sp, mode: vo})
}

func (c checks) Checks(cfg *config.Config) []doctor.Check {
	out := []doctor.Check{
		{Name: "speech.voice", Title: "Voice", Area: doctor.AreaVoice, Order: 10, Run: c.voice},
		{Name: "speech.recognizer", Title: "Recognizer", Area: doctor.AreaVoice, Order: 20, Run: c.recognizer},
		{Name: "speech.live", Title: "Live voice", Area: doctor.AreaVoice, Order: 25, Run: c.live},
		{Name: "speech.wake", Title: "Wake word", Area: doctor.AreaVoice, Order: 30, Run: c.wake},
	}
	local := cfg.GetBool(speechconfig.WakeEnabled) && speech.Normal(cfg.GetString(speechconfig.WakeCapture)) != speechconfig.CaptureClient
	if cfg.GetBool(speechconfig.HereEnabled) || local {
		out = append(out, doctor.Check{Name: "speech.audio", Title: "Sound system", Area: doctor.AreaVoice, Order: 32, Run: c.audio})
	}
	if cfg.GetBool(speechconfig.HereEnabled) && c.mode != nil {
		out = append(out, doctor.Check{Name: "speech.here", Title: "Voice mode on this computer", Area: doctor.AreaVoice, Order: 35,
			Run: c.here})
	}
	if cfg.GetBool(speechconfig.STTEnabled) {
		out = append(out, doctor.Check{Name: "speech.roundtrip", Title: "Speech round trip", Area: doctor.AreaVoice, Order: 40,
			Reach: doctor.Live, Limit: 2 * time.Minute, Run: c.roundtrip})
	}
	return out
}

// voice checks whether the configured tts.provider exists and is ready, or whether Automatic finds a ready voice.
func (c checks) voice(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	spoken := c.speech.Job(cfg).Speaking()
	h := spoken.Hindrance
	// A voice that cannot speak fails the check only while replies are read aloud.
	status := doctor.Note
	if cfg.GetBool(speechconfig.SpeakReplies) {
		status = doctor.Fail
	}
	switch {
	case h == nil:
		return []doctor.Finding{{Status: doctor.Good, Text: spoken.Voice.Title + " is ready"}}, nil
	case spoken.Voice.Name == "" && spoken.Chosen != "":
		return []doctor.Finding{{Status: doctor.Fail, Text: "Unknown voice " + spoken.Chosen, Key: "unknown",
			Fix: "Pick a voice with /speech <service>.", Repair: func(context.Context) (string, error) {
				return "Replies now use the first ready voice", cfg.Set(speechconfig.TTSProvider, speechconfig.AutoVoice)
			}}}, nil
	case spoken.Voice.Name == "":
		return []doctor.Finding{{Status: status, Text: "No voice is ready", Key: "none",
			Fix: "Set one up in /settings " + speechconfig.TTS + ", then pick it with /speech <service>."}}, nil
	}
	missing := cmp.Or(spoken.Standing.Missing, h.Sentence())
	return []doctor.Finding{{Status: status, Text: spoken.Voice.Title + " is not ready", Detail: strings.TrimSuffix(missing, "."), Key: "unready",
		Fix: voice.Fix(voice.Hindrance(cfg.Profile(), h), "/speech")}}, nil
}

// recognizer checks whether the configured STT provider exists and is ready when transcription is enabled.
func (c checks) recognizer(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(speechconfig.STTEnabled) {
		return nil, nil
	}
	// Resolve Automatic to the active recognizer.
	heard := c.speech.Job(cfg).Recognition(ctx)
	h := heard.Hindrance
	switch {
	case h == nil:
		return []doctor.Finding{{Status: doctor.Good, Text: heard.Recognizer.Title + " is ready"}}, nil
	case heard.Recognizer.Name == "" && heard.Chosen != "":
		return []doctor.Finding{{Status: doctor.Fail, Text: "Unknown recognizer " + heard.Chosen, Key: "unknown",
			Fix: "Pick a recognizer with /recognition <service>."}}, nil
	case heard.Recognizer.Name == "":
		return []doctor.Finding{{Status: doctor.Fail, Text: "No recognizer is ready", Key: "none",
			Fix: "Set one up in /settings " + speechconfig.STT + ", then pick it with /recognition <service>."}}, nil
	}
	missing := cmp.Or(heard.Standing.Missing, h.Sentence())
	return []doctor.Finding{{Status: doctor.Fail, Text: heard.Recognizer.Title + " is not ready", Detail: strings.TrimSuffix(missing, "."),
		Fix: strs.Full(missing) + " " + voice.Fix(voice.Hindrance(cfg.Profile(), h), "/recognition"), Key: "missing"}}, nil
}

// live checks whether the live voice service resolves and can open a session while spoken chats use live voice.
func (c checks) live(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if speech.Chosen(cfg, speechconfig.ChatMode) != speechconfig.LiveChat {
		return nil, nil
	}
	talk := c.speech.Job(cfg).Talking(ctx)
	h := talk.Hindrance
	switch {
	case h == nil:
		return []doctor.Finding{{Status: doctor.Good, Text: talk.Talker.Title + " is ready for live voice"}}, nil
	case talk.Talker.Name == "" && talk.Name != "":
		return []doctor.Finding{{Status: doctor.Fail, Text: "Unknown live voice service " + talk.Name, Key: "unknown",
			Fix: "Pick a live voice service with /voice live <service>.", Repair: func(context.Context) (string, error) {
				return "Live voice now uses the first ready service", cfg.Set(speechconfig.LiveService, speechconfig.AutoLive)
			}}}, nil
	case talk.Talker.Name == "":
		return []doctor.Finding{{Status: doctor.Fail, Text: "No live voice service is available", Key: "none",
			Fix: "Set up a live voice service in /settings " + speechconfig.Live + ", or run voice chats step by step with " +
				"/voice live off."}}, nil
	}
	missing := cmp.Or(talk.Standing.Missing, h.Sentence())
	return []doctor.Finding{{Status: doctor.Fail, Text: talk.Talker.Title + " is not ready for live voice", Detail: strings.TrimSuffix(missing, "."),
		Fix: strs.Full(missing) + " Set it up in /settings " + speechconfig.Live + ".", Key: "missing"}}, nil
}

// audio checks whether this computer can record and play sound, while its microphone listens for the wake word or runs voice mode.
func (c checks) audio(context.Context, *config.Config) ([]doctor.Finding, error) {
	env := audio.Detect()
	var out []doctor.Finding
	for _, p := range env.Problems {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: strs.Capital(p.Cause), Detail: p.Detail, Fix: p.Fix, Key: p.Cause})
	}
	for _, notice := range env.Notices {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: strings.TrimSuffix(notice, "."), Key: notice})
	}
	if len(env.Problems) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "This computer can record and play sound"})
	}
	return out, nil
}

// here checks that voice mode on this computer runs while voice.here.enabled is on, and offers to start it.
func (c checks) here(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	state := c.mode.Here(ctx, cfg)
	switch {
	case state.GetRunning() && state.GetSilent():
		return []doctor.Finding{{Status: doctor.Warn, Text: "Voice mode on this computer hears only silence", Key: "silent",
			Fix: strs.Full(state.GetHint())}}, nil
	case state.GetRunning():
		return []doctor.Finding{{Status: doctor.Good, Text: "Voice mode on this computer runs in profile " + state.GetProfile()}}, nil
	case !state.GetAvailable():
		return []doctor.Finding{{Status: doctor.Fail, Text: "Voice mode on this computer cannot run", Key: "unavailable",
			Fix: strs.Full(state.GetHint())}}, nil
	}
	return []doctor.Finding{{Status: doctor.Fail, Text: "Voice mode on this computer is on but does not run", Key: "stopped",
		Fix: "Start it with /voice here on.", Repair: func(ctx context.Context) (string, error) {
			if _, err := c.mode.StartHere(ctx, cfg, &speechv1.HereStartRequest{Profile: cfg.Profile()}); err != nil {
				return "", err
			}
			return "Voice mode on this computer started", nil
		}}}, nil
}

// wake checks whether the configured wake word engine is supported, keyed, and installed.
func (c checks) wake(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(speechconfig.WakeEnabled) {
		return nil, nil
	}
	rawProvider := strings.TrimSpace(cfg.GetString(speechconfig.WakeProvider))
	provider := speech.Normal(rawProvider)
	hasModel := c.speech.WakeModel(cfg, nil)
	engine, ok := c.speech.WakeEngine(cfg, provider, hasModel)
	if !ok {
		if provider == "" || provider == speechconfig.AutoWake {
			return []doctor.Finding{{Status: doctor.Fail, Text: "No wake word engine is available", Key: "none",
				Fix: "Install a wake word engine with /wake install."}}, nil
		}
		return []doctor.Finding{{Status: doctor.Fail, Text: "Unknown wake word engine " + cmp.Or(rawProvider, provider), Key: "unknown",
			Fix: "Pick a wake word engine with /wake provider <engine>.", Repair: func(context.Context) (string, error) {
				return "Reset wake word engine to automatic selection", cfg.Set(speechconfig.WakeProvider, speechconfig.AutoWake)
			}}}, nil
	}
	st, _ := c.speech.EngineStanding(cfg, engine.Name)
	switch {
	case !st.Supported:
		return []doctor.Finding{{Status: doctor.Fail, Text: engine.Title + " has no build for this computer, so wake word detection is unavailable",
			Key: "unsupported", Fix: "Pick another wake word engine with /wake provider <engine>."}}, nil
	case !st.Keyed:
		fix := "Set its access key, held in " + engine.KeyEnv + ", with /wake key <key>."
		if engine.KeyLink != "" {
			fix += " Get an access key at " + engine.KeyLink + "."
		}
		return []doctor.Finding{{Status: doctor.Fail, Text: engine.Title + " is missing an access key, so wake word detection is unavailable", Key: "key",
			Fix: fix}}, nil
	case !st.Ready:
		missing := cmp.Or(st.Missing, engine.Title+" is not installed.")
		return []doctor.Finding{{Status: doctor.Fail, Text: engine.Title + " is not ready for wake word detection",
			Detail: strings.TrimSuffix(missing, "."), Key: "missing", Fix: strs.Full(st.Fix)}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: engine.Title + " is ready for wake word detection"}}, nil
}

// roundtrip synthesizes a test sentence and transcribes it back to verify end-to-end speech.
func (c checks) roundtrip(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	job := c.speech.Job(cfg)
	dir, err := os.MkdirTemp("", "icebath-doctor-speech-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	spoken := job.TextToSpeech(ctx, speech.Call{Text: sentence, OutputPath: filepath.Join(dir, "check.ogg")})
	if !spoken.Success {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Speech synthesis failed", Detail: strs.Line(spoken.Error), Key: "silent",
			Fix: "Check the voice with /speech status, or pick another with /speech <service>."}}, nil
	}
	heard := job.Transcribe(ctx, spoken.FilePath, "", "doctor")
	if !heard.Success {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Speech recognition failed", Detail: strs.Line(heard.Error), Key: "deaf",
			Fix: "Check the recognizer with /recognition status, or pick another with /recognition <service>."}}, nil
	}
	want, got := words(sentence), map[string]bool{}
	for _, word := range words(heard.Text) {
		got[word] = true
	}
	found := 0
	for _, word := range want {
		if got[word] {
			found++
		}
	}
	if 2*found < len(want) {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Transcribed text did not match synthesized speech", Detail: "transcribed “" +
			strings.TrimSpace(heard.Text) + "”", Key: "misheard",
			Fix: "Check the recognizer's language and model in /settings " + speechconfig.STT + "."}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Speech round trip succeeded (" + spoken.Provider + " -> " + heard.Provider + ")"}}, nil
}

// words returns lowercase alphanumeric tokens from text.
func words(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}
