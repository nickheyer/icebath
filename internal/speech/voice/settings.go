package voice

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
)

// Settings returns the voice settings of cfg's profile and the standing of its recognizer, voice and wake word, as SpeechService.Voice
// reports them. direct tells whether the client asking runs where voice.client_direct lets it call online speech services itself.
func Settings(ctx context.Context, sp *speech.Speech, profiles *profile.Profiles, cfg *config.Config, direct bool) *speechv1.VoiceReply {
	job := sp.Reading(cfg)
	mode := &speechv1.Mode{
		Speak: cfg.GetBool(speechconfig.SpeakReplies), BargeIn: cfg.GetBool(speechconfig.BargeIn),
		BargeInGrace: cfg.GetDuration(speechconfig.BargeInGrace).Seconds(), BargeInMultiplier: job.Float(speechconfig.BargeInMultiplier),
		MaxRecording: cfg.GetDuration(speechconfig.MaxRecording).Seconds(), SilenceDuration: job.Float(speechconfig.SilenceDuration),
		SilenceThreshold: int32(cfg.GetInt(speechconfig.SilenceThreshold)), StopPhrases: speech.StopPhrases(cfg),
		EchoTranscripts: cfg.GetBool(speechconfig.EchoTranscripts), ChatMode: speechconfig.ChainedChat, ClientDirect: job.DirectFor(direct),
		HandsFree: cfg.GetBool(speechconfig.HandsFree), SilentLimit: int32(max(1, cfg.GetInt(speechconfig.SilentLimit))),
		SpeakScope: scope(cfg),
	}
	if speech.Chosen(cfg, speechconfig.ChatMode) == speechconfig.LiveChat {
		mode.ChatMode = speechconfig.LiveChat
	}
	// Recognition, speaking and the wake word are resolved at the same time.
	var heard *speechv1.Recognition
	var spoken *speechv1.Speaking
	var woken *speechv1.Wake
	var wg sync.WaitGroup
	wg.Go(func() { heard = recognition(ctx, job) })
	wg.Go(func() { spoken = speaking(job) })
	wg.Go(func() { woken = wakeOf(sp, profiles, job) })
	wg.Wait()
	return &speechv1.VoiceReply{Profile: cfg.Profile(), Mode: mode, Recognition: heard, Speaking: spoken, Wake: woken}
}

// scope returns voice.speak_scope, ScopeAll unless it says voice_only.
func scope(cfg *config.Config) string {
	if speech.Chosen(cfg, speechconfig.SpeakScope) == speechconfig.ScopeVoiceOnly {
		return speechconfig.ScopeVoiceOnly
	}
	return speechconfig.ScopeAll
}

// recognition builds the recognition status message from a speech job.
func recognition(ctx context.Context, job *speech.Job) *speechv1.Recognition {
	cfg := job.Config
	r := job.Recognition(ctx)
	out := &speechv1.Recognition{Enabled: cfg.GetBool(speechconfig.STTEnabled), Provider: r.Name, Label: r.Label(), Chosen: r.Chosen,
		Title: r.Recognizer.Title, State: r.Standing.State, Hindrance: Hindrance(cfg.Profile(), r.Hindrance)}
	out.Live = r.Hindrance == nil && cfg.GetBool(speechconfig.Streaming) && !r.Recognizer.Local && r.Recognizer.Live != nil
	return out
}

// speaking builds the speaking status message from a speech job.
func speaking(job *speech.Job) *speechv1.Speaking {
	s := job.Speaking()
	return &speechv1.Speaking{Voice: s.Name, Chosen: s.Chosen, Title: cmp.Or(s.Voice.Title, s.Chosen), Ready: s.Hindrance == nil, Streams: job.Streams(),
		Least: int32(max(1, job.Config.GetInt(speechconfig.StreamingMinLen))), State: s.Standing.State, Hindrance: Hindrance(job.Config.Profile(), s.Hindrance)}
}

// wakeOf returns the resolved wake word settings and the phrases of the enrolled profiles when routing is on.
func wakeOf(sp *speech.Speech, profiles *profile.Profiles, job *speech.Job) *speechv1.Wake {
	cfg := job.Config
	wake := &speechv1.Wake{
		Enabled: cfg.GetBool(speechconfig.WakeEnabled), Surface: cfg.GetString(speechconfig.WakeSurface), InputDevice: cfg.GetString(speechconfig.WakeInput),
		Provider: speech.Normal(cfg.GetString(speechconfig.WakeProvider)), Phrase: speech.WakePhrase(cfg),
		Sensitivity: job.Float(speechconfig.WakeSensitivity), Frames: int32(min(10, max(1, cfg.GetInt(speechconfig.WakeConfirmationFrames)))),
		NewSession: cfg.GetBool(speechconfig.WakeNewSession), Routing: cfg.GetBool(speechconfig.WakeProfileRouting), Settings: speech.WakeSettings(cfg),
		Capture: cmp.Or(speech.Normal(cfg.GetString(speechconfig.WakeCapture)), speechconfig.AutoWake),
	}
	for _, engine := range sp.Engines(cfg) {
		if engine.KeyEnv != "" && strings.TrimSpace(job.Getenv(engine.KeyEnv)) != "" && !slices.Contains(wake.Keys, engine.KeyEnv) {
			wake.Keys = append(wake.Keys, engine.KeyEnv)
		}
	}
	if wake.Provider == "" {
		wake.Provider = speechconfig.AutoWake
	}
	wake.Sensitivity = min(1, max(0, wake.Sensitivity))
	if wake.Routing && profiles != nil {
		wake.Profiles = enrolled(sp, profiles)
	}
	return wake
}

// enrolled returns the wake phrase of each profile whose wake word is on.
func enrolled(sp *speech.Speech, profiles *profile.Profiles) []*speechv1.Phrase {
	names, err := profiles.List()
	if err != nil {
		return nil
	}
	var out []*speechv1.Phrase
	for _, name := range names {
		cfg, err := sp.Profile(name)
		if err != nil || !cfg.GetBool(speechconfig.WakeEnabled) {
			continue
		}
		out = append(out, &speechv1.Phrase{Profile: name, Phrase: speech.WakePhrase(cfg)})
	}
	return out
}

// Hindrance converts a speech.Hindrance into its proto form, removing credentials a service may have echoed into its cause.
func Hindrance(profile string, h *speech.Hindrance) *speechv1.Hindrance {
	if h == nil {
		return nil
	}
	return &speechv1.Hindrance{Cause: Clean(profile, h.Cause), Lack: speechv1.Lack(h.Lack), Service: h.Service, Install: h.Install}
}

// Clean removes credentials from error text bound for a client, since services echo the submitted key or bearer in their errors.
func Clean(profile, text string) string {
	if text == "" {
		return ""
	}
	return redact.Text(profile, text, redact.Mode{Force: true})
}
