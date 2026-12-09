package status

import (
	"cmp"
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

// The voice the agent reads with, the recognizer that hears the user and the wake word, in the full report: each with whether it can
// work as the profile has it set up
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	job := r.speech.Job(cfg)
	name := cfg.GetString(speechconfig.TTSProvider)
	voice := status.Row{Label: "Voice", Value: name, Mark: status.Bad, Notes: []string{"This icebath has no voice with that name."}}
	if found, ok := r.speech.Voice(cfg, name); ok {
		voice = status.Row{Label: "Voice", Value: found.Title, Mark: status.Good}
		if found.Ready != nil && !found.Ready(job) {
			voice.Value, voice.Mark = found.Title+", not ready", status.Warn
			voice.Notes = []string{"It lacks its key or its engine. Set it up in /voice."}
		}
	}
	if cfg.GetBool(speechconfig.SpeakReplies) {
		replies := "Read aloud"
		if cfg.GetString(speechconfig.SpeakScope) == speechconfig.ScopeVoiceOnly {
			replies = "Read aloud, in chats only the replies to voice"
		}
		voice.Rows = append(voice.Rows, status.Row{Label: "Replies", Value: replies})
	}
	hearing := status.Row{Label: "Recognizer", Value: "Turned off", Mark: status.Off}
	if cfg.GetBool(speechconfig.STTEnabled) {
		// The recognizer that hears now, Automatic resolved to the service it stands for
		heard := job.Recognition(ctx)
		switch h := heard.Hindrance; {
		case h == nil:
			hearing = status.Row{Label: "Recognizer", Value: heard.Recognizer.Title, Mark: status.Good}
		case heard.Recognizer.Name == "" && heard.Chosen != "":
			hearing = status.Row{Label: "Recognizer", Value: heard.Chosen, Mark: status.Bad, Notes: []string{"This icebath has no recognizer with that name."}}
		case heard.Recognizer.Name == "":
			hearing = status.Row{Label: "Recognizer", Value: "None ready", Mark: status.Bad, Notes: []string{"Set one up in /voice."}}
		default:
			hearing = status.Row{Label: "Recognizer", Value: heard.Recognizer.Title, Mark: status.Warn,
				Notes: []string{strs.Full(cmp.Or(heard.Standing.Missing, h.Sentence()))}}
		}
	}
	wake := status.Row{Label: "Wake word", Value: "Turned off", Mark: status.Off}
	if cfg.GetBool(speechconfig.WakeEnabled) {
		wake = status.Row{Label: "Wake word", Value: "“" + speech.WakePhrase(cfg) + "”",
			Mark: status.Good}
		if provider := cfg.GetString(speechconfig.WakeProvider); provider != speechconfig.AutoWake {
			if engine, ok := r.speech.Engine(cfg, provider); ok {
				wake.Value += ", heard by " + engine.Title
			}
		}
	}
	return []status.Section{{Name: status.Voice, Rows: []status.Row{voice, hearing, wake}}}
}
