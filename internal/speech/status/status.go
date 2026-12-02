package status

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	speech *speech.Speech
}

func Register(host *status.Status, sp *speech.Speech) {
	host.Register(report{speech: sp})
}

// The voice the agent reads with, the recognizer that hears the person and the wake word, in the full report: each with whether it can
// work as the profile has it set up
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	job := r.speech.Job(cfg)
	name := strs.Filled(cfg.GetString(speechconfig.TTSProvider), speechconfig.DefaultVoice)
	voice := status.Row{Label: "Voice", Value: name, Mark: status.Bad, Notes: []string{"This icebath has no voice of that name."}}
	if found, ok := r.speech.Voice(cfg, name); ok {
		voice = status.Row{Label: "Voice", Value: found.Title, Mark: status.Good}
		if found.Ready != nil && !found.Ready(job) {
			voice.Value, voice.Mark = found.Title+", not ready", status.Warn
			voice.Notes = []string{"It lacks its key or its engine. Set it up in /voice."}
		}
	}
	if cfg.GetBool(speechconfig.SpeakReplies) {
		voice.Rows = append(voice.Rows, status.Row{Label: "Replies", Value: "Read aloud"})
	}
	hearing := status.Row{Label: "Recognizer", Value: "Turned off", Mark: status.Off}
	if cfg.GetBool(speechconfig.STTEnabled) {
		name := cfg.GetString(speechconfig.STTProvider)
		hearing = status.Row{Label: "Recognizer", Value: name, Mark: status.Bad, Notes: []string{"This icebath has no recognizer of that name."}}
		if found, ok := r.speech.Recognizer(cfg, name); ok {
			hearing = status.Row{Label: "Recognizer", Value: found.Title, Mark: status.Good}
			if found.Missing != nil {
				if missing := found.Missing(ctx, job); missing != "" {
					hearing.Mark, hearing.Notes = status.Warn, []string{strs.Full(missing)}
				}
			}
		}
	}
	wake := status.Row{Label: "Wake word", Value: "Turned off", Mark: status.Off}
	if cfg.GetBool(speechconfig.WakeEnabled) {
		wake = status.Row{Label: "Wake word", Value: "“" + strs.Filled(cfg.GetString(speechconfig.WakePhrase), speechconfig.DefaultPhrase) + "”",
			Mark: status.Good}
		if provider := cfg.GetString(speechconfig.WakeProvider); provider != "" && provider != speechconfig.AutoWake {
			if engine, ok := r.speech.Engine(cfg, provider); ok {
				wake.Value += ", heard by " + engine.Title
			}
		}
	}
	return []status.Section{{Name: status.Voice, Rows: []status.Row{voice, hearing, wake}}}
}
