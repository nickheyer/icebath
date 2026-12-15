package doctor

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// sentence is the test phrase synthesized and transcribed during the live round-trip check.
const sentence = "The quick brown fox jumps over the lazy dog."

type checks struct {
	speech *speech.Speech
}

// Register adds voice, recognizer, live voice, wake word, and live round-trip checks.
func Register(host *doctor.Doctor, sp *speech.Speech) {
	host.Register(checks{speech: sp})
}

func (c checks) Checks(cfg *config.Config) []doctor.Check {
	out := []doctor.Check{
		{Name: "speech.voice", Title: "Voice", Area: doctor.AreaVoice, Order: 10, Run: c.voice},
		{Name: "speech.recognizer", Title: "Recognizer", Area: doctor.AreaVoice, Order: 20, Run: c.recognizer},
		{Name: "speech.live", Title: "Live voice", Area: doctor.AreaVoice, Order: 25, Run: c.live},
		{Name: "speech.wake", Title: "Wake word", Area: doctor.AreaVoice, Order: 30, Run: c.wake},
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
			Fix: "Pick a voice in /voice.", Repair: func(context.Context) (string, error) {
				return "Replies now use the first ready voice", cfg.Set(speechconfig.TTSProvider, speechconfig.AutoVoice)
			}}}, nil
	case spoken.Voice.Name == "":
		return []doctor.Finding{{Status: status, Text: "No voice is ready", Key: "none", Fix: "Set one up in /voice."}}, nil
	}
	missing := cmp.Or(spoken.Standing.Missing, h.Sentence())
	return []doctor.Finding{{Status: status, Text: spoken.Voice.Title + " is not ready", Detail: strings.TrimSuffix(missing, "."), Key: "unready",
		Fix: "Configure " + spoken.Voice.Title + " in /voice, or select another voice."}}, nil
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
			Fix: "Pick a recognizer in /voice."}}, nil
	case heard.Recognizer.Name == "":
		return []doctor.Finding{{Status: doctor.Fail, Text: "No recognizer is ready", Key: "none", Fix: "Set one up in /voice."}}, nil
	}
	missing := cmp.Or(heard.Standing.Missing, h.Sentence())
	return []doctor.Finding{{Status: doctor.Fail, Text: heard.Recognizer.Title + " is not ready", Detail: strings.TrimSuffix(missing, "."),
		Fix: strs.Full(missing) + " Set it up in /voice.", Key: "missing"}}, nil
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
			Fix: "Pick a live voice service in /voice.", Repair: func(context.Context) (string, error) {
				return "Live voice now uses the first ready service", cfg.Set(speechconfig.LiveService, speechconfig.AutoLive)
			}}}, nil
	case talk.Talker.Name == "":
		return []doctor.Finding{{Status: doctor.Fail, Text: "No live voice service is available", Key: "none",
			Fix: "Set up a live voice service in /voice, or switch Chat style to Step by step."}}, nil
	}
	missing := cmp.Or(talk.Standing.Missing, h.Sentence())
	return []doctor.Finding{{Status: doctor.Fail, Text: talk.Talker.Title + " is not ready for live voice", Detail: strings.TrimSuffix(missing, "."),
		Fix: strs.Full(missing) + " Set it up in /voice.", Key: "missing"}}, nil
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
				Fix: "Set up a wake word engine in /wake."}}, nil
		}
		return []doctor.Finding{{Status: doctor.Fail, Text: "Unknown wake word engine " + cmp.Or(rawProvider, provider), Key: "unknown",
			Fix: "Pick a wake word engine in /wake.", Repair: func(context.Context) (string, error) {
				return "Reset wake word engine to automatic selection", cfg.Set(speechconfig.WakeProvider, speechconfig.AutoWake)
			}}}, nil
	}
	st, _ := c.speech.EngineStanding(cfg, engine.Name)
	switch {
	case !st.Supported:
		return []doctor.Finding{{Status: doctor.Fail, Text: engine.Title + " has no build for this computer, so wake word detection is unavailable",
			Key: "unsupported", Fix: "Pick another wake word engine in /wake."}}, nil
	case !st.Keyed:
		fix := "Set " + engine.KeyEnv + " in /wake."
		if engine.KeyLink != "" {
			fix += " Get an access key at " + engine.KeyLink + "."
		}
		return []doctor.Finding{{Status: doctor.Fail, Text: engine.Title + " is missing an access key, so wake word detection is unavailable", Key: "key",
			Fix: fix}}, nil
	case !st.Ready:
		missing := cmp.Or(st.Missing, engine.Title+" is not installed.")
		return []doctor.Finding{{Status: doctor.Fail, Text: engine.Title + " is not ready for wake word detection",
			Detail: strings.TrimSuffix(missing, "."), Key: "missing", Fix: strs.Full(missing) + " Set it up in /wake."}}, nil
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
			Fix: "Check the voice in /voice."}}, nil
	}
	heard := job.Transcribe(ctx, spoken.FilePath, "", "doctor")
	if !heard.Success {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Speech recognition failed", Detail: strs.Line(heard.Error), Key: "deaf",
			Fix: "Check the recognizer in /voice."}}, nil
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
			strings.TrimSpace(heard.Text) + "”", Key: "misheard", Fix: "Check the recognizer language and model in /voice."}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Speech round trip succeeded (" + spoken.Provider + " -> " + heard.Provider + ")"}}, nil
}

// words returns lowercase alphanumeric tokens from text.
func words(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}
