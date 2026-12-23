package status

import (
	"cmp"
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/internal/speech/voice"
	"github.com/lotekrelay/icebath/v2/internal/status"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	speech *speech.Speech
	// mode runs voice mode on this computer, which the row "This computer" reports
	mode *voice.Voice
}

// Register adds the voice section of the status report, with voice mode on this computer as vo runs it.
func Register(host *status.Status, sp *speech.Speech, vo *voice.Voice) {
	host.Register(report{speech: sp, mode: vo})
}

// Sections reports voice, recognizer, live voice, wake word and voice mode on this computer in the full status output.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	job := r.speech.Job(cfg)
	// Resolves the active reply voice, expanding Automatic if selected.
	spoken := job.Speaking()
	var reader status.Row
	switch h := spoken.Hindrance; {
	case h == nil:
		reader = status.Row{Label: "Voice", Value: spoken.Voice.Title, Mark: status.Good}
	case spoken.Voice.Name == "" && spoken.Chosen != "":
		reader = status.Row{Label: "Voice", Value: spoken.Chosen, Mark: status.Bad, Notes: []string{"Unrecognized voice name. Pick one with /speech <service>."}}
	case spoken.Voice.Name == "":
		reader = status.Row{Label: "Voice", Value: "None ready", Mark: status.Bad,
			Notes: []string{"Set one up in /settings " + speechconfig.TTS + "."}}
	default:
		reader = status.Row{Label: "Voice", Value: spoken.Voice.Title + ", not ready", Mark: status.Warn,
			Notes: []string{strs.Full(cmp.Or(spoken.Standing.Missing, h.Sentence())) + " " + voice.Fix(voice.Hindrance(cfg.Profile(), h), "/speech")}}
	}
	if cfg.GetBool(speechconfig.SpeakReplies) {
		replies := "Read aloud"
		if cfg.GetString(speechconfig.SpeakScope) == speechconfig.ScopeVoiceOnly {
			replies = "Read aloud, only replies to voice"
		}
		reader.Rows = append(reader.Rows, status.Row{Label: "Replies", Value: replies})
	}
	hearing := status.Row{Label: "Recognizer", Value: "Turned off", Mark: status.Off}
	if cfg.GetBool(speechconfig.STTEnabled) {
		// Resolve Automatic to the active recognizer.
		heard := job.Recognition(ctx)
		switch h := heard.Hindrance; {
		case h == nil:
			hearing = status.Row{Label: "Recognizer", Value: heard.Recognizer.Title, Mark: status.Good}
		case heard.Recognizer.Name == "" && heard.Chosen != "":
			hearing = status.Row{Label: "Recognizer", Value: heard.Chosen, Mark: status.Bad,
				Notes: []string{"Unrecognized recognizer name. Pick one with /recognition <service>."}}
		case heard.Recognizer.Name == "":
			hearing = status.Row{Label: "Recognizer", Value: "None ready", Mark: status.Bad,
				Notes: []string{"Set one up in /settings " + speechconfig.STT + "."}}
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
			live = status.Row{Label: "Live voice", Value: talk.Name, Mark: status.Bad,
				Notes: []string{"Unrecognized live voice service name. Pick one with /voice live <service>."}}
		case talk.Talker.Name == "":
			live = status.Row{Label: "Live voice", Value: "None ready", Mark: status.Bad,
				Notes: []string{"Set one up in /settings " + speechconfig.Live + "."}}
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
				Notes: []string{"Unrecognized wake word engine. Pick one with /wake provider <engine>."}}
		case !ok:
			wake = status.Row{Label: "Wake word", Value: phrase, Mark: status.Bad,
				Notes: []string{"No wake word engine is available. Install one with /wake install."}}
		default:
			value := phrase
			if provider != "" && provider != speechconfig.AutoWake {
				value += " (" + engine.Title + ")"
			}
			st, _ := r.speech.EngineStanding(cfg, engine.Name)
			switch {
			case !st.Ready:
				mark := status.Warn
				if !st.Supported {
					mark = status.Bad
				}
				wake = status.Row{Label: "Wake word", Value: value, Mark: mark,
					Notes: []string{strs.Full(cmp.Or(st.Missing, engine.Title+" is not ready.")) + " " + st.Fix}}
			default:
				wake = status.Row{Label: "Wake word", Value: value, Mark: status.Good}
			}
		}
	}
	rows := []status.Row{reader, hearing, live, wake}
	if r.mode != nil {
		rows = append(rows, r.here(ctx, ask))
	}
	return []status.Section{{Name: status.Voice, Rows: rows}}
}

// here reports voice mode on this computer: where it is, which phrase starts it and which devices it uses, or why it does not run.
func (r report) here(ctx context.Context, ask status.Ask) status.Row {
	cfg := ask.Config
	state := r.mode.Here(ctx, cfg)
	if !state.GetRunning() {
		if !state.GetEnabled() {
			return status.Row{Label: "This computer", Value: "Turned off", Mark: status.Off}
		}
		return status.Row{Label: "This computer", Value: "Not running", Mark: status.Bad, Notes: []string{strs.Full(cmp.Or(state.GetHint(),
			"Start it with /voice here on."))}}
	}
	value := strings.ToLower(strings.TrimPrefix(state.GetStage().String(), "VOICE_STAGE_"))
	value = strs.Capital(strings.ReplaceAll(value, "_", " "))
	if state.GetTrigger() == speechv1.Trigger_TRIGGER_WAKE_SERVER {
		value += ", “" + state.GetPhrase() + "”"
	}
	row := status.Row{Label: "This computer", Value: value, Mark: status.Good}
	row.Rows = append(row.Rows, status.Row{Label: "Microphone", Value: cmp.Or(state.GetInput().GetName(), "Default")},
		status.Row{Label: "Speaker", Value: cmp.Or(state.GetOutput().GetName(), "Default")})
	if state.GetSilent() {
		row.Mark = status.Warn
		row.Notes = append(row.Notes, strs.Full(state.GetHint()))
	}
	return row
}
