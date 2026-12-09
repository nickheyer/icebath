package app

import (
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// voiceRow is one row on the Voice page: an option, a Voice part that opens its page, the record key, or the advanced options row.
type voiceRow struct {
	setting  *configv1.Setting
	part     string
	record   bool
	advanced bool
}

// partAbout gives each Voice part the detail line that explains the part under the row that opens its page.
var partAbout = map[string]string{
	speechconfig.STT:  "Service used for speech recognition.",
	speechconfig.TTS:  "The voice that reads replies aloud.",
	speechconfig.Wake: "Say a phrase to start talking, hands-free.",
}

// partTitle gives the title for each Voice part.
var partTitle = map[string]string{speechconfig.STT: "Speech to text", speechconfig.TTS: "Text to speech", speechconfig.Wake: "Wake word"}

// open shows the first Voice view: the switches, the part rows, then the options with the record key among them and the advanced
// options row. When target is set, open goes to the target after the settings load.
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
				return []string{partAbout[row.part]}
			case row.record:
				return []string{"The key that starts and stops a recording in a session."}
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

// recording returns the detail lines about recording on this computer that Voice input shows: the steps that fix what blocks recording,
// and the notices about how the sound reaches icebath.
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

// switches lists the Voice switches that come first on the page: voice input, spoken replies and, while replies are spoken, which chat
// replies are read aloud.
var switches = []string{speechconfig.Input, speechconfig.SpeakReplies, speechconfig.SpeakScope}

// voiceOptions returns the Voice options from the Voice section, without the switches. shown includes the advanced options while they are
// few, and behind contains them when they are many.
func (p *page) voiceOptions() (shown, behind []*configv1.Setting) {
	return p.section(speechconfig.Voice, switches...)
}

// voiceRows lists the rows on the Voice page: the switches, the part rows, the options with the record key after the first option, and
// the advanced options row. It returns nil until the settings load, and when they fail to load.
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
		// The record key row goes right after the first option, which sets what happens once the user speaks, because that key starts
		// the recording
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
		return []string{partTitle[row.part], opens, p.partState(row.part)}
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

// switchCells returns the cells for an option row. When a switch is on but cannot work, it adds the reason after the value: Voice input
// while icebath cannot hear the user, and Speak replies while replies cannot be read aloud. The first reason comes from the hearing check
// and the second from the speaking state.
func (p *page) switchCells(setting *configv1.Setting) []string {
	cells := p.options.Cells(setting)
	if len(cells) < 3 {
		return cells
	}
	t, mode := p.kit.Env.Theme, p.voice.GetMode()
	switch setting.GetKey() {
	case speechconfig.Input:
		if mode.GetInput() && !p.hearing.Ready() {
			cells[2] += " · " + render.Warm("Can't hear you yet", t)
		}
	case speechconfig.SpeakReplies:
		if s := p.voice.GetSpeaking(); mode.GetSpeak() && s.GetHindrance() != nil {
			cells[2] += " · " + render.Warm(s.GetState(), t)
		}
	}
	return cells
}

// partState returns the state text on a Voice part row: the service in use and its state, Automatic with the service it uses, or Off.
// The wake word row reports whether the wake word is on and whether it can listen.
func (p *page) partState(part string) string {
	t := p.kit.Env.Theme
	switch part {
	case speechconfig.STT:
		r := p.voice.GetRecognition()
		switch {
		case !r.GetEnabled():
			return render.Warm("Off", t)
		case r.GetChosen() == "" && r.GetHindrance() != nil:
			return "Automatic · " + render.Warm("None is ready", t)
		case r.GetChosen() == "":
			return "Automatic · " + r.GetTitle()
		}
		return r.GetTitle() + " · " + p.stateWords(r.GetState(), r.GetHindrance() != nil)
	case speechconfig.TTS:
		s := p.voice.GetSpeaking()
		return s.GetTitle() + " · " + p.stateWords(s.GetState(), s.GetHindrance() != nil)
	}
	switch w := p.voice.GetWake(); {
	case !w.GetEnabled():
		return "Off"
	case !p.wake.Available:
		return "On · " + render.Warm("Can't listen", t)
	case elsewhere(w):
		return "On · " + render.Warm(p.options.Setting(speechconfig.WakeSurface).GetShown()+" only", t)
	case p.live != nil && p.live.Silent:
		return "On · " + render.Warm("Hears only silence", t)
	}
	return "On · Listens for “" + p.shownPhrase() + "”"
}

// stateWords returns state in the warm color when hindered is true, otherwise in the good color.
func (p *page) stateWords(state string, hindered bool) string {
	if hindered {
		return render.Warm(state, p.kit.Env.Theme)
	}
	return render.Good(state, p.kit.Env.Theme)
}

// openPart opens the page for a Voice part.
func (p *page) openPart(part string) tea.Cmd {
	switch part {
	case speechconfig.STT:
		return p.servicesPage(recognizers)
	case speechconfig.TTS:
		return p.servicesPage(voices)
	}
	return p.wakePage()
}

// reach goes to target: a part page, a service or listener page inside a part, or a row in the first view with a note about what to do
// there.
func (p *page) reach(target string) tea.Cmd {
	switch target {
	case AtRecognition:
		return p.openPart(speechconfig.STT)
	case AtSpeech:
		return p.openPart(speechconfig.TTS)
	case AtWake:
		return p.openPart(speechconfig.Wake)
	case AtWakeOn:
		open := p.openPart(speechconfig.Wake)
		return tea.Batch(open, p.landWake(p.wakeList))
	case AtInput:
		p.selectRow(func(row voiceRow) bool { return row.setting.GetKey() == speechconfig.Input })
		if key := p.kit.Env.Keys.Reach(RecordAction); key != "" {
			return p.hub.Say("Turn on Input to talk with "+key+".", cards.NoteInfo)
		}
		return p.hub.Say("Turn on Input, and give the record key a key to talk with.", cards.NoteInfo)
	case AtSpeaking:
		// The Text to speech row already shows the state for the voice that reads replies, so no note repeats it
		p.selectRow(func(row voiceRow) bool { return row.part == speechconfig.TTS })
		return nil
	}
	// A part:name target opens the page for one service or program in that part, or for one wake word listener, by name
	part, name, _ := strings.Cut(target, ":")
	switch {
	case name == "":
	case part == AtRecognition:
		return tea.Batch(p.openPart(speechconfig.STT), p.servicePage(recognizers, name))
	case part == AtSpeech:
		return tea.Batch(p.openPart(speechconfig.TTS), p.servicePage(voices, name))
	case part == AtWake:
		return tea.Batch(p.openPart(speechconfig.Wake), p.listenersPage(name))
	}
	return nil
}

// selectRow selects the first row in the first view that match accepts.
func (p *page) selectRow(match func(row voiceRow) bool) {
	for i, row := range p.voiceRows() {
		if match(row) {
			p.root.Select(i)
			return
		}
	}
}
