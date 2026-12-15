package status

import (
	"cmp"
	"context"
	"strings"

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

// Sections reports voice, recognizer, live voice, and wake word status in the full status output.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	job := r.speech.Job(cfg)
	// Resolves the active reply voice, expanding Automatic if selected.
	spoken := job.Speaking()
	var voice status.Row
	switch h := spoken.Hindrance; {
	case h == nil:
		voice = status.Row{Label: "Voice", Value: spoken.Voice.Title, Mark: status.Good}
	case spoken.Voice.Name == "" && spoken.Chosen != "":
		voice = status.Row{Label: "Voice", Value: spoken.Chosen, Mark: status.Bad, Notes: []string{"Unrecognized voice name."}}
	case spoken.Voice.Name == "":
		voice = status.Row{Label: "Voice", Value: "None ready", Mark: status.Bad, Notes: []string{"Configure a voice in /voice."}}
	default:
		voice = status.Row{Label: "Voice", Value: spoken.Voice.Title + ", not ready", Mark: status.Warn,
			Notes: []string{strs.Full(cmp.Or(spoken.Standing.Missing, h.Sentence())) + " Configure it in /voice."}}
	}
	if cfg.GetBool(speechconfig.SpeakReplies) {
		replies := "Read aloud"
		if cfg.GetString(speechconfig.SpeakScope) == speechconfig.ScopeVoiceOnly {
			replies = "Read aloud, voice replies only in chats"
		}
		voice.Rows = append(voice.Rows, status.Row{Label: "Replies", Value: replies})
	}
	hearing := status.Row{Label: "Recognizer", Value: "Turned off", Mark: status.Off}
	if cfg.GetBool(speechconfig.STTEnabled) {
		// Resolve Automatic to the active recognizer.
		heard := job.Recognition(ctx)
		switch h := heard.Hindrance; {
		case h == nil:
			hearing = status.Row{Label: "Recognizer", Value: heard.Recognizer.Title, Mark: status.Good}
		case heard.Recognizer.Name == "" && heard.Chosen != "":
			hearing = status.Row{Label: "Recognizer", Value: heard.Chosen, Mark: status.Bad, Notes: []string{"Unrecognized recognizer name."}}
		case heard.Recognizer.Name == "":
			hearing = status.Row{Label: "Recognizer", Value: "None ready", Mark: status.Bad, Notes: []string{"Configure a recognizer in /voice."}}
		default:
			hearing = status.Row{Label: "Recognizer", Value: heard.Recognizer.Title, Mark: status.Warn,
				Notes: []string{strs.Full(cmp.Or(heard.Standing.Missing, h.Sentence()))}}
		}
	}
	live := status.Row{Label: "Live voice", Value: "Turned off", Mark: status.Off}
	if speech.Chosen(cfg, speechconfig.ChatMode) == speechconfig.LiveChat {
		// Resolve Automatic to the live voice service a session would open with.
		talk := job.Talking(ctx)
		switch h := talk.Hindrance; {
		case h == nil:
			live = status.Row{Label: "Live voice", Value: talk.Talker.Title, Mark: status.Good}
		case talk.Talker.Name == "" && talk.Name != "":
			live = status.Row{Label: "Live voice", Value: talk.Name, Mark: status.Bad, Notes: []string{"Unrecognized live voice service name."}}
		case talk.Talker.Name == "":
			live = status.Row{Label: "Live voice", Value: "None ready", Mark: status.Bad, Notes: []string{"Configure a live voice service in /voice."}}
		default:
			live = status.Row{Label: "Live voice", Value: talk.Talker.Title, Mark: status.Warn,
				Notes: []string{strs.Full(cmp.Or(talk.Standing.Missing, h.Sentence()))}}
		}
	}
	wake := status.Row{Label: "Wake word", Value: "Turned off", Mark: status.Off}
	if cfg.GetBool(speechconfig.WakeEnabled) {
		phrase := "“" + speech.WakePhrase(cfg) + "”"
		rawProvider := strings.TrimSpace(cfg.GetString(speechconfig.WakeProvider))
		provider := speech.Normal(rawProvider)
		hasModel := r.speech.WakeModel(cfg, nil)
		engine, ok := r.speech.WakeEngine(cfg, provider, hasModel)
		switch {
		case !ok && provider != "" && provider != speechconfig.AutoWake:
			wake = status.Row{Label: "Wake word", Value: phrase + " (" + cmp.Or(rawProvider, provider) + ")", Mark: status.Bad,
				Notes: []string{"Unrecognized wake word engine. Configure it in /wake."}}
		case !ok:
			wake = status.Row{Label: "Wake word", Value: phrase, Mark: status.Bad,
				Notes: []string{"No wake word engine is available. Configure it in /wake."}}
		default:
			value := phrase
			if provider != "" && provider != speechconfig.AutoWake {
				value += " (" + engine.Title + ")"
			}
			st, _ := r.speech.EngineStanding(cfg, engine.Name)
			switch {
			case !st.Supported:
				wake = status.Row{Label: "Wake word", Value: value, Mark: status.Bad,
					Notes: []string{strs.Full(cmp.Or(st.Missing, engine.Title+" has no build for this computer.")) + " Pick another engine in /wake."}}
			case !st.Ready:
				wake = status.Row{Label: "Wake word", Value: value, Mark: status.Warn,
					Notes: []string{strs.Full(cmp.Or(st.Missing, engine.Title+" is not ready.")) + " Configure it in /wake."}}
			default:
				wake = status.Row{Label: "Wake word", Value: value, Mark: status.Good}
			}
		}
	}
	return []status.Section{{Name: status.Voice, Rows: []status.Row{voice, hearing, live, wake}}}
}
