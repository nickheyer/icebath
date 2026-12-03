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

// Sentence the round trip speaks and expects to hear back
const sentence = "The quick brown fox jumps over the lazy dog."

type checks struct {
	speech *speech.Speech
}

// Registers the checks of the voice, the recognizer and the wake word of the profile, and a live round trip of a sentence spoken and heard
func Register(host *doctor.Doctor, sp *speech.Speech) {
	host.Register(checks{speech: sp})
}

func (c checks) Checks(cfg *config.Config) []doctor.Check {
	out := []doctor.Check{
		{Name: "speech.voice", Title: "Voice", Area: doctor.AreaVoice, Order: 10, Run: c.voice},
		{Name: "speech.recognizer", Title: "Recognizer", Area: doctor.AreaVoice, Order: 20, Run: c.recognizer},
		{Name: "speech.wake", Title: "Wake word", Area: doctor.AreaVoice, Order: 30, Run: c.wake},
	}
	if cfg.GetBool(speechconfig.STTEnabled) {
		out = append(out, doctor.Check{Name: "speech.roundtrip", Title: "Speech spoken and heard", Area: doctor.AreaVoice, Order: 40,
			Reach: doctor.Live, Limit: 2 * time.Minute, Run: c.roundtrip})
	}
	return out
}

// Whether the voice the profile reads with is one icebath has and can speak now; one not ready matters most where replies are read aloud
func (c checks) voice(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	name := cfg.GetString(speechconfig.TTSProvider)
	found, ok := c.speech.Voice(cfg, name)
	if !ok {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The voice " + name + " is none icebath has", Key: "unknown",
			Fix: "Pick a voice in /voice.", Repair: func(context.Context) (string, error) {
				return "Replies are read with the default voice", cfg.Set(speechconfig.TTSProvider, speechconfig.DefaultVoice)
			}}}, nil
	}
	if found.Ready != nil && !found.Ready(c.speech.Job(cfg)) {
		status := doctor.Note
		if cfg.GetBool(speechconfig.SpeakReplies) {
			status = doctor.Fail
		}
		return []doctor.Finding{{Status: status, Text: found.Title + " can't speak yet", Key: "unready",
			Fix: "Give " + found.Title + " its key or engine in /voice, or pick another voice there."}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: found.Title + " can speak"}}, nil
}

// Whether the recognizer the profile hears with is one icebath has and can transcribe now, when the profile turned speech to text on
func (c checks) recognizer(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(speechconfig.STTEnabled) {
		return nil, nil
	}
	// The recognizer that hears now, Automatic resolved to the service it stands for
	heard := c.speech.Job(cfg).Recognition(ctx)
	h := heard.Hindrance
	switch {
	case h == nil:
		return []doctor.Finding{{Status: doctor.Good, Text: heard.Recognizer.Title + " can transcribe"}}, nil
	case heard.Recognizer.Name == "" && heard.Chosen != "":
		return []doctor.Finding{{Status: doctor.Fail, Text: "The recognizer " + heard.Chosen + " is none icebath has", Key: "unknown",
			Fix: "Pick a recognizer in /voice."}}, nil
	case heard.Recognizer.Name == "":
		return []doctor.Finding{{Status: doctor.Fail, Text: "No recognizer is ready", Key: "none", Fix: "Set one up in /voice."}}, nil
	}
	missing := cmp.Or(heard.Standing.Missing, h.Sentence())
	return []doctor.Finding{{Status: doctor.Fail, Text: heard.Recognizer.Title + " can't transcribe", Detail: strings.TrimSuffix(missing, "."),
		Fix: strs.Full(missing) + " Set it up in /voice.", Key: "missing"}}, nil
}

// Whether the engine that hears the wake word is one icebath has with a build for this computer, when the wake word is on
func (c checks) wake(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(speechconfig.WakeEnabled) {
		return nil, nil
	}
	provider := cfg.GetString(speechconfig.WakeProvider)
	engine, ok := c.speech.WakeEngine(cfg, provider, false)
	switch {
	case !ok:
		return []doctor.Finding{{Status: doctor.Fail, Text: "No engine icebath has hears the wake word " + provider, Key: "unknown",
			Fix: "Pick a wake word engine in /wake.", Repair: func(context.Context) (string, error) {
				return "The wake word engine is picked for this computer", cfg.Set(speechconfig.WakeProvider, speechconfig.AutoWake)
			}}}, nil
	case engine.Supported != nil && !engine.Supported(c.speech):
		return []doctor.Finding{{Status: doctor.Fail, Text: engine.Title + " has no build for this computer, so the wake word is never heard",
			Key: "unsupported", Fix: "Pick another wake word engine in /wake."}}, nil
	case engine.Key && strings.TrimSpace(cfg.Getenv(speechconfig.AccessKeyEnv)) == "":
		return []doctor.Finding{{Status: doctor.Fail, Text: engine.Title + " has no access key, so the wake word is never heard", Key: "key",
			Fix: "Set " + speechconfig.AccessKeyEnv + " in /wake; Picovoice gives one free at https://console.picovoice.ai."}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: engine.Title + " listens for the wake word"}}, nil
}

// A sentence spoken by the voice into a file and transcribed by the recognizer, passing when most of its words come back
func (c checks) roundtrip(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	job := c.speech.Job(cfg)
	dir, err := os.MkdirTemp("", "icebath-doctor-speech-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	spoken := job.TextToSpeech(ctx, speech.Call{Text: sentence, OutputPath: filepath.Join(dir, "check.ogg")})
	if !spoken.Success {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The voice did not speak", Detail: strs.Line(spoken.Error), Key: "silent",
			Fix: "Check the voice in /voice."}}, nil
	}
	heard := job.Transcribe(ctx, spoken.FilePath, "", "doctor")
	if !heard.Success {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The recognizer heard nothing", Detail: strs.Line(heard.Error), Key: "deaf",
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
		return []doctor.Finding{{Status: doctor.Fail, Text: "The recognizer did not hear what the voice said", Detail: "heard “" +
			strs.Clip(strings.TrimSpace(heard.Text), 120) + "”", Key: "misheard", Fix: "Check the language and the model of the recognizer in /voice."}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "A sentence spoken by " + spoken.Provider + " was heard back by " + heard.Provider}}, nil
}

// Words of a text in lower case, without its marks
func words(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}
