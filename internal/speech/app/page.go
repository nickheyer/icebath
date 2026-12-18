package app

import (
	"slices"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// voiceRow represents a row on the root Voice page.
type voiceRow struct {
	setting  *configv1.Setting
	part     string
	record   bool
	advanced bool
}

// partAbout maps each Voice subsection to its detail description.
var partAbout = sync.OnceValue(func() map[string]string {
	return map[string]string{
		speechconfig.STT:  "Service used for speech recognition.",
		speechconfig.TTS:  "Voice that reads replies aloud.",
		speechconfig.Live: "A voice model that talks and passes work to the agent, in apps that offer live voice.",
		speechconfig.Wake: "Say a phrase to start talking, hands-free.",
	}
})

// partTitle maps each Voice subsection to its display title.
var partTitle = sync.OnceValue(func() map[string]string {
	return map[string]string{speechconfig.STT: "Speech to text", speechconfig.TTS: "Text to speech", speechconfig.Live: "Live voice",
		speechconfig.Wake: "Wake word"}
})

// open builds the root Voice page and navigates to target after settings load.
func (p *page) open(target string) tea.Cmd {
	t := p.kit.Env.Theme
	var shown []voiceRow
	p.root = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Voice",
		Glyph:   t.Glyphs.Session,
		Key:     "voice",
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: configapp.Columns,
		Rows: func() [][]string {
			shown = p.voiceRows()
			cells := make([][]string, len(shown))
			for i, row := range shown {
				cells[i] = p.voiceCells(row)
			}
			return cells
		},
		Group: func(i int) string {
			if row := shown[i]; row.part != "" || row.setting != nil && slices.Contains(switches, row.setting.GetKey()) {
				return ""
			}
			return "Options"
		},
		Detail: func(i int) []string {
			switch row := shown[i]; {
			case row.setting.GetKey() == speechconfig.Input:
				return append(p.options.Detail(row.setting), p.recording()...)
			case row.setting != nil:
				return p.options.Detail(row.setting)
			case row.part != "":
				return []string{partAbout()[row.part]}
			case row.record:
				return []string{"Key that starts and stops recording in a session."}
			}
			return nil
		},
		Facts: func(i int) []render.Fact { return p.options.Facts(shown[i].setting) },
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return nil
			}
			switch row := shown[i]; {
			case row.setting != nil:
				return p.options.Hints(row.setting)
			case row.record:
				return []wm.Hint{{Action: "hub.use", Label: "change"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				switch row := shown[i]; {
				case row.setting != nil:
					return p.options.Change(row.setting)
				case row.part != "":
					return p.openPart(row.part)
				case row.record:
					return p.kit.Open(keysScreen, RecordAction)
				}
				return p.advanced(speechconfig.Voice, switches...)
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if setting := shown[i].setting; setting != nil {
					return p.options.Reset(l, setting)
				}
				return nil
			},
		},
	})
	p.root.ToggleDetail()
	hub, cmd := p.kit.Show(Voice, p.root)
	p.hub = hub
	p.options = configapp.NewRows(p.kit, hub, p.settings, p.profile)
	p.watch(p.root)
	return tea.Batch(cmd, p.load(func() tea.Cmd { return p.reach(target) }))
}

// recording returns setup steps and audio notices for voice input on this machine.
func (p *page) recording() []string {
	t := p.kit.Env.Theme
	var lines []string
	if r := p.hearing.Recording; r != nil && r.Detail != "" {
		for _, step := range strings.Split(r.Detail, "\n") {
			lines = append(lines, render.Warm(step, t))
		}
	}
	for _, notice := range p.hearing.Notices {
		lines = append(lines, render.Dim(notice, t))
	}
	return lines
}

// switches lists the top-level Voice toggles shown before the subsection rows.
var switches = []string{speechconfig.Input, speechconfig.SpeakReplies, speechconfig.SpeakScope}

// voiceOptions returns Voice settings excluding the top-level switches.
func (p *page) voiceOptions() (shown, behind []*configv1.Setting) {
	return p.section(speechconfig.Voice, switches...)
}

// voiceRows builds the rows for the root Voice page, or returns nil if not loaded or failed.
func (p *page) voiceRows() []voiceRow {
	if !p.loaded || p.err != nil {
		return nil
	}
	var rows []voiceRow
	for _, setting := range p.settingsOf(switches...) {
		rows = append(rows, voiceRow{setting: setting})
	}
	for _, part := range parts {
		rows = append(rows, voiceRow{part: part})
	}
	shown, behind := p.voiceOptions()
	for i, setting := range shown {
		rows = append(rows, voiceRow{setting: setting})
		// Place the Record key row right after the first option.
		if i == 0 {
			rows = append(rows, voiceRow{record: true})
		}
	}
	if len(behind) > 0 {
		rows = append(rows, voiceRow{advanced: true})
	}
	return rows
}

func (p *page) voiceCells(row voiceRow) []string {
	t := p.kit.Env.Theme
	opens := render.Dim(t.Glyphs.Forward, t)
	switch {
	case row.setting != nil:
		return p.switchCells(row.setting)
	case row.part != "":
		return []string{partTitle()[row.part], opens, p.partState(row.part)}
	case row.record:
		key := p.kit.Env.Keys.Reach(RecordAction)
		if !p.kit.Env.Keys.AtDefault(RecordAction) {
			if key != "" {
				key += render.Dim(" · ", t)
			}
			key += render.Dim("changed", t)
		}
		return []string{"Record key", "", key}
	}
	return p.advancedRow(speechconfig.Voice, switches...)
}

// switchCells returns row cells for a setting, appending any active runtime hindrance.
func (p *page) switchCells(setting *configv1.Setting) []string {
	cells := p.options.Cells(setting)
	if len(cells) < 3 {
		return cells
	}
	t, mode := p.kit.Env.Theme, p.voice.GetMode()
	switch setting.GetKey() {
	case speechconfig.Input:
		if mode.GetInput() && !p.hearing.Ready() {
			cells[2] += " · " + render.Warm("Audio input unavailable", t)
		}
	case speechconfig.SpeakReplies:
		if s := p.voice.GetSpeaking(); mode.GetSpeak() && s.GetHindrance() != nil {
			cells[2] += " · " + render.Warm(s.GetState(), t)
		}
	}
	return cells
}

// partState returns the status summary for a Voice subsection row.
func (p *page) partState(part string) string {
	t := p.kit.Env.Theme
	switch part {
	case speechconfig.STT:
		r := p.voice.GetRecognition()
		switch {
		case !r.GetEnabled():
			return render.Warm("Off", t)
		case r.GetChosen() == "" && r.GetHindrance() != nil:
			return "Automatic · " + render.Warm("None ready", t)
		case r.GetChosen() == "":
			return "Automatic · " + r.GetTitle()
		}
		return r.GetTitle() + " · " + p.stateWords(r.GetState(), r.GetHindrance() != nil)
	case speechconfig.TTS:
		s := p.voice.GetSpeaking()
		switch {
		case s.GetChosen() == "" && s.GetHindrance() != nil:
			return "Automatic · " + render.Warm("None ready", t)
		case s.GetChosen() == "":
			return "Automatic · " + s.GetTitle()
		}
		return s.GetTitle() + " · " + p.stateWords(s.GetState(), s.GetHindrance() != nil)
	case speechconfig.Live:
		if p.voice.GetMode().GetChatMode() != speechconfig.LiveChat {
			return "Off"
		}
		chosen, auto := p.chosen(talkers), p.find(talkers, p.automatic(talkers))
		switch s := p.find(talkers, chosen); {
		case chosen == "" && auto == nil:
			return "On · Automatic · " + render.Warm("None ready", t)
		case chosen == "":
			return "On · Automatic · " + auto.GetTitle()
		case s == nil:
			return "On · " + render.Warm(chosen+" is not offered", t)
		default:
			return "On · " + s.GetTitle() + " · " + p.stateWords(s.GetState(), s.GetHindrance() != nil)
		}
	}
	switch w := p.voice.GetWake(); {
	case !w.GetEnabled():
		return "Off"
	case !p.wake.Available:
		return "On · " + render.Warm("Cannot listen", t)
	case elsewhere(w):
		return "On · " + render.Warm(p.options.Setting(speechconfig.WakeSurface).GetShown()+" only", t)
	case p.live != nil && p.live.Silent:
		return "On · " + render.Warm("Silent input only", t)
	}
	return "On · Listening for “" + p.shownPhrase() + "”"
}

// stateWords styles state with the warning or success theme color.
func (p *page) stateWords(state string, hindered bool) string {
	if hindered {
		return render.Warm(state, p.kit.Env.Theme)
	}
	return render.Good(state, p.kit.Env.Theme)
}

// openPart opens a Voice subsection page.
func (p *page) openPart(part string) tea.Cmd {
	switch part {
	case speechconfig.STT:
		return p.servicesPage(recognizers)
	case speechconfig.TTS:
		return p.servicesPage(voices)
	case speechconfig.Live:
		return p.servicesPage(talkers)
	}
	return p.wakePage()
}

// reach navigates to target after the initial load.
func (p *page) reach(target string) tea.Cmd {
	switch target {
	case AtRecognition:
		return p.openPart(speechconfig.STT)
	case AtSpeech:
		return p.openPart(speechconfig.TTS)
	case AtLive:
		return p.openPart(speechconfig.Live)
	case AtWake:
		return p.openPart(speechconfig.Wake)
	case AtWakeOn:
		open := p.openPart(speechconfig.Wake)
		return tea.Batch(open, p.landWake(p.wakeList))
	case AtInput:
		p.selectRow(func(row voiceRow) bool { return row.setting.GetKey() == speechconfig.Input })
		if key := p.kit.Env.Keys.Reach(RecordAction); key != "" {
			return p.hub.Say("Enable Input to talk with "+key+".", cards.NoteInfo)
		}
		return p.hub.Say("Enable Input and assign a Record key to use voice input.", cards.NoteInfo)
	case AtSpeaking:
		// The Text to speech row already displays the current voice state.
		p.selectRow(func(row voiceRow) bool { return row.part == speechconfig.TTS })
		return nil
	}
	// A part:name target opens the matching service, program, live voice service, or wake listener page.
	part, name, _ := strings.Cut(target, ":")
	switch {
	case name == "":
	case part == AtRecognition:
		return tea.Batch(p.openPart(speechconfig.STT), p.servicePage(recognizers, name))
	case part == AtSpeech:
		return tea.Batch(p.openPart(speechconfig.TTS), p.servicePage(voices, name))
	case part == AtLive:
		return tea.Batch(p.openPart(speechconfig.Live), p.servicePage(talkers, name))
	case part == AtWake:
		return tea.Batch(p.openPart(speechconfig.Wake), p.listenersPage(name))
	}
	return nil
}

// selectRow selects the first row matching match.
func (p *page) selectRow(match func(row voiceRow) bool) {
	for i, row := range p.voiceRows() {
		if match(row) {
			p.root.Select(i)
			return
		}
	}
}
