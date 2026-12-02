package app

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/packages"
	packagesapp "github.com/nickheyer/icebath/v2/internal/packages/app"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/speech/voice"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	speechv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/proto"
)

// Row of the page of the wake word: an option, its phrase, its listener, Speech to text while the wake word waits for it, or the row of its
// advanced options
type wakeRow struct {
	setting     *configv1.Setting
	phrase      bool
	listener    bool
	recognition bool
	advanced    bool
}

// How the listeners of the wake word stand on this machine with the wake settings of one read of voice: found as voice is read, off the UI
// loop, since finding it out looks for their builds, their files and their Python sets here
type listening struct {
	// Every listener, in the order the speech of this machine lists them
	engines []speech.Engine
	// How each listener stands, by name
	standing map[string]voice.Standing
	// The listener the settings pick and the one Automatic picks, each with whether a listener is called so
	chosen, automatic speech.Engine
	known, automated  bool
}

// How the listeners stand with the wake settings on this machine, with the settings of the profile here: off the UI loop
func listen(sp *speech.Speech, here *config.Config, w *speechv1.Wake) listening {
	l := listening{engines: sp.Engines(here), standing: map[string]voice.Standing{}}
	l.chosen, l.known = voice.Listener(sp, here, w)
	l.automatic, l.automated = voice.Listener(sp, here, automatic(w))
	for _, e := range append(slices.Clone(l.engines), l.chosen, l.automatic) {
		if _, found := l.standing[e.Name]; !found && e.Name != "" {
			l.standing[e.Name] = voice.EngineStanding(sp, here, w, e)
		}
	}
	return l
}

// How the listener stands, as it was found
func (l listening) of(e speech.Engine) voice.Standing { return l.standing[e.Name] }

// Options of the wake word: those of its section but its switch, the advanced ones in place while they are few
func (p *page) wakeOptions() (shown, behind []*configv1.Setting) {
	return p.section(speechconfig.Wake, speechconfig.WakeEnabled)
}

// Rows of the page of the wake word: its switch, its phrase, its listener, Speech to text while that is the step the wake word misses, then
// its options. The row that does a missing step is always on the page
func (p *page) wakeRows() []wakeRow {
	if !p.loaded || p.err != nil {
		return nil
	}
	var rows []wakeRow
	for _, setting := range p.settingsOf(speechconfig.WakeEnabled) {
		rows = append(rows, wakeRow{setting: setting})
	}
	rows = append(rows, wakeRow{phrase: true}, wakeRow{listener: true})
	if p.wake.Row == voice.AtRecognition {
		rows = append(rows, wakeRow{recognition: true})
	}
	shown, behind := p.wakeOptions()
	for _, setting := range shown {
		rows = append(rows, wakeRow{setting: setting})
	}
	if len(behind) > 0 {
		rows = append(rows, wakeRow{advanced: true})
	}
	return rows
}

// What keeps the wake word from listening in this app, as one warm line: what it can't do here, the place it listens in, a microphone that
// gives only silence; empty while nothing does
func (p *page) wakeLine() string {
	w := p.voice.GetWake()
	switch {
	case !p.wake.Available:
		return p.wake.Line()
	case w.GetEnabled() && elsewhere(w):
		place := p.options.Setting(speechconfig.WakeSurface).GetShown()
		return "Place is set to " + place + ", so this app does not listen. Set it to This app or Anywhere to listen here."
	case p.live != nil && p.live.Listening && p.live.Silent:
		return "The microphone gives only silence. " + p.live.Hint
	case p.live != nil && p.live.Device.Error != "" && w.GetEnabled():
		return p.live.Hint
	}
	return ""
}

// Opens the page of the wake word over the first view
func (p *page) wakePage() tea.Cmd {
	t := p.kit.Env.Theme
	var shown []wakeRow
	var list *cards.List
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Wake word",
		Glyph:   t.Glyphs.Session,
		Key:     "voice:" + speechconfig.Wake,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			lines := []string{"Say a phrase to start talking, hands-free."}
			if line := p.wakeLine(); p.loaded && p.err == nil && line != "" {
				lines = append(lines, render.Warm(line, t))
			}
			return lines
		},
		Columns: configapp.Columns,
		Rows: func() [][]string {
			shown = p.wakeRows()
			cells := make([][]string, len(shown))
			for i, row := range shown {
				cells[i] = p.wakeCells(row)
			}
			return cells
		},
		Detail: func(i int) []string {
			switch row := shown[i]; {
			case row.setting != nil:
				return p.options.Detail(row.setting, list.Cut(i, 2))
			case row.phrase:
				return []string{"The words you say to start a recording."}
			case row.listener:
				return []string{"Which listener hears the wake phrase."}
			case row.recognition:
				return []string{partAbout[speechconfig.STT]}
			}
			return []string{"Settings of the wake word that few people change."}
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return nil
			}
			switch row := shown[i]; {
			case row.setting != nil:
				return p.options.Hints(row.setting)
			case row.phrase:
				hints := []wm.Hint{{Action: "hub.use", Label: "change"}}
				if p.ownPhrase() != "" {
					hints = append(hints, wm.Hint{Action: "hub.remove", Label: "reset"})
				}
				return hints
			case row.listener:
				if st := p.listenerFix(); st != nil {
					return []wm.Hint{{Action: "hub.use", Label: st.verb}, {Action: "hub.edit", Label: "open"}}
				}
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				switch row := shown[i]; {
				case row.setting.GetKey() == speechconfig.WakeEnabled && !p.voice.GetWake().GetEnabled() && !p.wake.Available:
					return p.landWake(list)
				case row.setting != nil:
					return p.options.Change(row.setting)
				case row.phrase:
					return p.askPhrase()
				case row.listener:
					if st := p.listenerFix(); st != nil {
						return st.run()
					}
					return p.listenersPage("")
				case row.recognition:
					return p.openPart(speechconfig.STT)
				}
				return p.advanced(speechconfig.Wake, speechconfig.WakeEnabled)
			},
			"hub.edit": func(_ *cards.List, i int) tea.Cmd {
				if shown[i].listener {
					return p.listenersPage("")
				}
				return nil
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				switch row := shown[i]; {
				case row.setting != nil:
					return p.options.Reset(l, row.setting)
				case row.phrase && p.ownPhrase() != "":
					return p.write("The wake phrase is back to its default.", map[string]any{speechconfig.WakePhrase: nil})
				}
				return nil
			},
		},
	})
	list.ToggleDetail()
	p.watch(list)
	p.wakeList = list
	return p.hub.Push(list)
}

// Turning the wake word on with a step missing: nothing turns on, the cursor lands on the row that does the step, and the note says what to
// do there first, or, while the switch is on already, that the wake word listens once it is done. The switch and /wake on both come here,
// off the one answer of whether the wake word can listen
func (p *page) landWake(list *cards.List) tea.Cmd {
	if list == nil || p.wake.Available {
		return nil
	}
	// A page just opened has not read its rows yet
	list.Refresh()
	for i, row := range p.wakeRows() {
		switch {
		case p.wake.Row == voice.AtListener && row.listener, p.wake.Row == voice.AtRecognition && row.recognition,
			p.wake.Row == voice.AtMicrophone && row.setting.GetKey() == speechconfig.WakeInput:
			list.Select(i)
		}
	}
	if p.voice.GetWake().GetEnabled() {
		return p.hub.Say(p.wake.First+", and the wake word starts listening.", cards.NoteInfo)
	}
	return p.hub.Say(p.wake.First+" first, then turn on Listen.", cards.NoteInfo)
}

// The step that fixes what keeps the listener in effect from listening, picked by name or by Automatic alike, which its row on the page
// of the wake word does: installing it, giving it its access key or its model file, or picking another; nil while it can listen
func (p *page) listenerFix() *step {
	if !p.listen.known {
		return &step{verb: "pick", run: func() tea.Cmd { return p.listenersPage("") }}
	}
	e := p.listen.chosen
	switch s := p.listen.of(e); s.State {
	case speech.NotInstalled, voice.NeedsAccessKey:
		for _, st := range p.listenerActs(e, s) {
			if st.fixes {
				return &st
			}
		}
	case voice.NeedsModelFile:
		if setting := p.options.Setting(e.Model); setting != nil {
			st := p.settingStep(e, s, setting)
			return &st
		}
	case speech.CantRun:
		return &step{verb: "pick", run: func() tea.Cmd { return p.listenersPage("") }}
	}
	return nil
}

func (p *page) wakeCells(row wakeRow) []string {
	t := p.kit.Env.Theme
	opens := render.Dim(t.Glyphs.Forward, t)
	switch {
	case row.setting != nil:
		return p.options.Cells(row.setting)
	case row.phrase:
		mark := ""
		if p.ownPhrase() != "" {
			mark = render.Cool("●", t)
		}
		return []string{"Phrase", mark, p.shownPhrase()}
	case row.listener:
		w := p.voice.GetWake()
		e, known := p.listen.chosen, p.listen.known
		if !known {
			return []string{"Listener", opens, render.Warm(w.GetProvider()+" · "+speech.CantRun, t)}
		}
		title := e.Title
		if auto(w) {
			title = "Automatic · " + e.Title
		}
		standing := p.listen.of(e)
		return []string{"Listener", opens, title + " · " + p.stateWords(standing.State, standing.Cause != "")}
	case row.recognition:
		return []string{partTitle[speechconfig.STT], opens, p.partState(speechconfig.STT)}
	}
	return p.advancedRow(speechconfig.Wake, speechconfig.WakeEnabled)
}

// Whether the wake settings have it listen somewhere other than this app
func elsewhere(w *speechv1.Wake) bool {
	surface := strings.ToLower(strings.TrimSpace(w.GetSurface()))
	return surface != "" && surface != speechconfig.AutoWake && surface != "tui"
}

// Whether the wake settings leave the listener to the automatic choice
func auto(w *speechv1.Wake) bool {
	return w.GetProvider() == "" || w.GetProvider() == speechconfig.AutoWake
}

// The phrase the profile set of its own, empty while it holds the default: read from the value of its setting once for each value
func (p *page) ownPhrase() string {
	value := p.options.Setting(speechconfig.WakePhrase).GetValue()
	if value != p.phrase.value {
		p.phrase.value, p.phrase.own = value, plain(value)
	}
	return p.phrase.own
}

// The phrase the rows of the page show: the profile's own as it is written, every ${NAME} in it kept, else the one icebath gives it, which
// names no variable
func (p *page) shownPhrase() string {
	if own := p.ownPhrase(); own != "" {
		return own
	}
	return p.voice.GetWake().GetPhrase()
}

// Asks for the wake phrase, empty putting back the one icebath gives it
func (p *page) askPhrase() tea.Cmd {
	help := "Such as hey computer. Leave it empty for hey icebath, or hey and the name of the profile while Routing is on."
	var form *cards.Form
	form = cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  "Phrase",
		Fields: []cards.Field{{ID: "value", Label: "Phrase", Help: help, Value: p.ownPhrase(), Select: true}},
		Submit: "Save",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			text := strings.ToLower(strs.Line(values["value"]))
			note := "The wake phrase is back to its default."
			var value any
			if text != "" {
				note, value = "The wake phrase is now “"+text+"”.", text
			}
			return tea.Batch(p.hub.Close(form), p.write(note, map[string]any{speechconfig.WakePhrase: value}))
		},
	})
	return p.hub.Push(form)
}

// Row of the list of listeners: the automatic choice, or a listener
type listenerRow struct {
	auto   bool
	engine speech.Engine
}

// Wake settings as they would pick the listener automatically
func automatic(w *speechv1.Wake) *speechv1.Wake {
	copied := proto.Clone(w).(*speechv1.Wake)
	copied.Provider = speechconfig.AutoWake
	return copied
}

// Opens the listeners: Automatic, then each listener with how it stands, the one in use marked; enter uses one that is ready, else opens
// its page
func (p *page) listenersPage(open string) tea.Cmd {
	t := p.kit.Env.Theme
	var rows []listenerRow
	var list *cards.List
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Listener",
		Glyph:   t.Glyphs.Session,
		Key:     "voice:wake:listeners",
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro:   func() []string { return []string{"Which listener hears the wake phrase."} },
		Columns: configapp.Columns,
		Rows: func() [][]string {
			rows = []listenerRow{{auto: true}}
			for _, e := range p.listen.engines {
				rows = append(rows, listenerRow{engine: e})
			}
			cells := make([][]string, len(rows))
			for i, row := range rows {
				cells[i] = p.listenerCells(row)
			}
			return cells
		},
		Detail: func(i int) []string {
			lines := []string{"A listener that hears any phrase, or the one you gave a model file."}
			e, known := rows[i].engine, true
			if rows[i].auto {
				e, known = p.listen.automatic, p.listen.automated
			} else {
				lines = []string{e.About + "."}
			}
			if s := p.listen.of(e); known && s.Cause != "" {
				lines = append(lines, render.Warm(strs.Full(s.Cause), t))
			}
			return lines
		},
		Empty: func() string { return "No listener is installed." },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(rows) {
				return nil
			}
			switch row := rows[i]; {
			case row.auto && auto(p.voice.GetWake()):
				if st := p.listenerFix(); st != nil {
					return []wm.Hint{{Action: "hub.use", Label: st.verb}}
				}
				return nil
			case row.auto:
				return []wm.Hint{{Action: "hub.use", Label: "use"}}
			case p.listenerUsable(row.engine):
				return []wm.Hint{{Action: "hub.use", Label: "use"}, {Action: "hub.edit", Label: "open"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				switch row := rows[i]; {
				case row.auto && auto(p.voice.GetWake()):
					// Automatic does what its listener misses by the same step as that listener's page
					if st := p.listenerFix(); st != nil {
						return st.run()
					}
					return nil
				case row.auto:
					return p.write("The wake word now uses the listener that suits your phrase.", map[string]any{speechconfig.WakeProvider: nil})
				case p.listenerUsable(row.engine):
					return p.write(row.engine.Title+" now hears the wake phrase.", map[string]any{speechconfig.WakeProvider: row.engine.Name})
				}
				return p.listenerPage(rows[i].engine)
			},
			"hub.edit": func(_ *cards.List, i int) tea.Cmd {
				if !rows[i].auto {
					return p.listenerPage(rows[i].engine)
				}
				return nil
			},
		},
	})
	list.ToggleDetail()
	p.watch(list)
	cmd := p.hub.Push(list)
	// The listener named in hand, as a search of Settings that found it opens the listeners
	if open != "" {
		list.Refresh()
		for i, row := range rows {
			if row.engine.Name == open {
				list.Select(i)
			}
		}
	}
	return cmd
}

// Whether enter on a listener uses it: it can listen and it is not the one the settings name
func (p *page) listenerUsable(e speech.Engine) bool {
	w := p.voice.GetWake()
	return p.listen.of(e).Cause == "" && (auto(w) || speech.Normal(w.GetProvider()) != e.Name)
}

func (p *page) listenerCells(row listenerRow) []string {
	t := p.kit.Env.Theme
	w := p.voice.GetWake()
	if row.auto {
		e, known := p.listen.automatic, p.listen.automated
		state := ""
		if known {
			s := p.listen.of(e)
			state = e.Title + " · " + p.stateWords(s.State, s.Cause != "")
		}
		if auto(w) {
			state = render.Good(speech.InUse, t) + " · " + state
		}
		return []string{"Automatic", p.kit.Mark(true, auto(w)), state}
	}
	e := row.engine
	chosen := !auto(w) && speech.Normal(w.GetProvider()) == e.Name
	s := p.listen.of(e)
	state := p.stateWords(s.State, s.Cause != "")
	if chosen && s.Cause == "" {
		state = render.Good(speech.InUse, t)
	}
	return []string{e.Title, p.kit.Mark(true, chosen), state}
}

// Opens the page of a listener: using it, installing it, its access key, then its own settings
func (p *page) listenerPage(e speech.Engine) tea.Cmd {
	t := p.kit.Env.Theme
	var steps []step
	var view *cards.List
	view = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   e.Title,
		Glyph:   t.Glyphs.Session,
		Key:     "voice:wake:" + e.Name,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			if s := p.listen.of(e); s.Cause != "" {
				return []string{render.Warm(strs.Full(s.Cause), t)}
			}
			return []string{"Ready to listen."}
		},
		Columns: configapp.Columns,
		Rows: func() [][]string {
			steps = p.listenerSteps(e)
			cells := make([][]string, len(steps))
			for i, st := range steps {
				cells[i] = p.stepCells(st)
			}
			return cells
		},
		Group: func(i int) string {
			if steps[i].setting != nil {
				return "Options"
			}
			return ""
		},
		Detail: func(i int) []string {
			switch st := steps[i]; {
			case st.setting != nil:
				return p.options.Detail(st.setting, view.Cut(i, 2))
			case st.title == "Use":
				return []string{"Have " + e.Title + " hear the wake phrase from now on."}
			case st.title == "Install" && e.Fetch != nil:
				return []string{"Download " + e.Title + " onto this computer, and show how it goes."}
			case st.title == "Install":
				return []string{"Download " + e.Title + " onto this computer, and show how it goes."}
			}
			return []string{"Kept in your keys file as " + speechconfig.AccessKeyEnv + ". Picovoice gives one free at https://console.picovoice.ai."}
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(steps) {
				return nil
			}
			if st := steps[i]; st.setting != nil {
				return p.options.Hints(st.setting)
			}
			return []wm.Hint{{Action: "hub.use", Label: steps[i].verb}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if st := steps[i]; st.setting != nil {
					return p.options.Change(st.setting)
				}
				return steps[i].run()
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if st := steps[i]; st.setting != nil {
					return p.options.Reset(l, st.setting)
				}
				return nil
			},
		},
	})
	view.ToggleDetail()
	p.watch(view)
	return p.hub.Push(view)
}

// Rows of the page of a listener as it stands now: what it does, then its own settings
func (p *page) listenerSteps(e speech.Engine) []step {
	s := p.listen.of(e)
	steps := p.listenerActs(e, s)
	everyday, advanced := p.options.Section(speechconfig.Wake + "." + e.Name)
	for _, setting := range append(everyday, advanced...) {
		steps = append(steps, p.settingStep(e, s, setting))
	}
	return steps
}

// Row of a setting of a listener: a file or a folder looked for on this computer, and the model file it misses asked for in place
func (p *page) settingStep(e speech.Engine, s voice.Standing, setting *configv1.Setting) step {
	st := step{setting: setting}
	// A file or a folder of a listener is read where the wake word listens, on the computer this app runs on, so it is looked for here
	if setting.GetPath() != nil {
		st.run = func() tea.Cmd { return p.changePath(setting) }
	}
	// The model file a listener misses, which its row on the page of the wake word asks for in place
	if setting.GetKey() == e.Model && s.State == voice.NeedsModelFile {
		st.fixes, st.verb = true, "change"
	}
	return st
}

// What can be done on the page of a listener as it stands: using it, installing it and giving it its access key
func (p *page) listenerActs(e speech.Engine, s voice.Standing) []step {
	t := p.kit.Env.Theme
	w := p.voice.GetWake()
	var steps []step
	if auto(w) || speech.Normal(w.GetProvider()) != e.Name {
		steps = append(steps, step{title: "Use", verb: "use",
			run: func() tea.Cmd {
				return p.write(e.Title+" now hears the wake phrase.", map[string]any{speechconfig.WakeProvider: e.Name})
			}})
	}
	switch {
	case s.State == speech.NotInstalled && e.Fetch != nil:
		steps = append(steps, step{title: "Install", value: render.Warm(speech.NotInstalled, t), verb: "install", fixes: true,
			run: func() tea.Cmd { return p.fetch(e) }})
	case s.State == speech.NotInstalled && e.Extra != "":
		steps = append(steps, step{title: "Install", value: render.Warm(speech.NotInstalled, t), verb: "install", fixes: true,
			run: func() tea.Cmd { return p.installHere(e.Title, e.Extra) }})
	}
	if e.Key {
		value := "Set"
		if strings.TrimSpace(w.GetAccessKey()) == "" {
			value = render.Warm("Not set", t)
		}
		steps = append(steps, step{title: "Access key", value: value, verb: "change", fixes: s.State == voice.NeedsAccessKey, run: func() tea.Cmd {
			help := "Picovoice gives one free at https://console.picovoice.ai. Kept in your keys file as " + speechconfig.AccessKeyEnv + "."
			return p.kit.Ask(p.hub, "Access key", cards.Field{Label: "Access key", Kind: cards.FieldSecret, Help: help}, "Save", func(text string) tea.Cmd {
				return p.putKey(e.Title, speechconfig.AccessKeyEnv, text)
			})
		}})
	}
	return steps
}

// Changes a setting of a listener that names a file or a folder. The listener reads it on the computer this app runs on, so the path is
// found here, a leading ~ the home folder of this computer, and must be there before it is kept whole, whichever computer keeps the
// settings. Empty puts the default back. The text is checked as it is sent; whether the file or folder is there is looked up off the UI
// loop, the form waiting meanwhile and saying under its field when it is not
func (p *page) changePath(setting *configv1.Setting) tea.Cmd {
	kind, what := cards.PathFile, "file"
	if setting.GetPath().GetKind() == configv1.PathKind_PATH_KIND_FOLDER {
		kind, what = cards.PathFolder, "folder"
	}
	var held string
	yaml.Unmarshal([]byte(setting.GetValue()), &held)
	// The whole path the text names on this computer, or what is wrong with how it is written
	written := func(typed string) (string, string) {
		if typed = strings.TrimSpace(typed); typed == "" {
			return "", ""
		}
		if path := fsx.ExpandHome(typed); filepath.IsAbs(path) {
			return filepath.Clean(path), ""
		}
		return "", "Write the whole path of the " + what + ", starting with / or ~."
	}
	help := []string{strs.Full(setting.GetDescription())}
	if more := setting.GetHelp(); more != "" {
		help = append(help, strs.Full(more))
	}
	help = append(help, "The whole path of the "+what+" on this computer, starting with / or ~. Tab completes it.")
	field := cards.Field{ID: "path", Label: setting.GetTitle(), Value: held, Select: true, Path: kind, Help: strings.Join(help, "\n"),
		Check: func(typed string) string { _, wrong := written(typed); return wrong }}
	var form *cards.Form
	form = cards.NewForm(p.kit.Env, cards.FormSpec{Title: setting.GetTitle(), Fields: []cards.Field{field}, Submit: "Save",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			path, _ := written(values["path"])
			switch path {
			case held:
				return p.hub.Close(form)
			case "":
				return tea.Batch(p.hub.Close(form), p.write(setting.GetTitle()+" is back to its default.", map[string]any{setting.GetKey(): nil}))
			}
			p.hub.Busy("Looking for the " + what + "…")
			form.SetBusy(true)
			return tui.Async(func() func() tea.Cmd {
				missing := ""
				switch {
				case kind == cards.PathFolder && !fsx.IsDir(path):
					missing = "There is no folder at " + path + " on this computer."
				case kind == cards.PathFile && !fsx.IsFile(path):
					missing = "There is no file at " + path + " on this computer."
				}
				return func() tea.Cmd {
					form.SetBusy(false)
					if missing != "" {
						p.hub.Quiet()
						form.SetError("path", missing)
						return nil
					}
					return tea.Batch(p.hub.Close(form), p.write(setting.GetTitle()+" is now "+path+".", map[string]any{setting.GetKey(): path}))
				}
			})
		}})
	return p.hub.Push(form)
}

// Installs the Python set of a listener on the computer this app runs on, where the wake word listens and where its listener is looked for,
// which is not the computer of a server the app is connected to; the steps shown on a job page as it goes, and the wake word that is on
// starts once it is
func (p *page) installHere(title, extra string) tea.Cmd {
	w, name := p.voice.GetWake(), p.voice.GetProfile()
	terminal, ctx := packagesapp.Terminal(p.kit), p.kit.Env.Ctx
	return p.installJob("Installing "+title, p.wakeOn(w), func(out tui.Output) tui.Outcome {
		cfg, err := p.sp.Profile(name)
		if err != nil {
			return tui.Outcome{Err: err}
		}
		h := p.sp.Packages()
		return packagesapp.Local(out, terminal, h, func(r packages.Reporter) (bool, error) {
			return h.Install(ctx, cfg, packages.InstallArgs{Names: []string{extra}}, r)
		})
	})
}

// Installs a listener whose install is a download onto this computer, the steps shown on a job page as it goes; the wake word that is on
// starts once it is
func (p *page) fetch(e speech.Engine) tea.Cmd {
	w := p.voice.GetWake()
	wake := &speech.Wake{Speech: p.sp, Profile: p.voice.GetProfile(), Phrase: w.GetPhrase(), Settings: w.GetSettings()}
	ctx := p.kit.Env.Ctx
	return p.installJob("Installing "+e.Title, p.wakeOn(w), func(out tui.Output) tui.Outcome {
		if err := e.Fetch(ctx, wake, func(line string) { out.Line(line, tui.TonePlain) }); err != nil {
			return tui.Outcome{Err: errors.New(e.Title + " was not installed. The error was: " + strings.TrimSuffix(tui.Reason(err), ".") + ".")}
		}
		return tui.Outcome{Note: e.Title + " is installed."}
	})
}

// What starts the wake word once its listener is installed, when the wake word is on
func (p *page) wakeOn(w *speechv1.Wake) func() tea.Cmd {
	return func() tea.Cmd {
		if !w.GetEnabled() {
			return nil
		}
		return p.follow(map[string]any{speechconfig.WakeEnabled: true})
	}
}

// Picker of a microphone of this computer: the default one first, in the zero words of the setting, then each microphone found; the one
// picked handed back by name
func microphones(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
	t := kit.Env.Theme
	var found []voice.Microphone
	loaded, failure := false, ""
	current := plain(ask.Values[ask.Key])
	type choice struct{ value, title, about string }
	choices := func() []choice {
		var out []choice
		for _, first := range ask.First {
			out = append(out, choice{value: first.ID, title: first.Title, about: first.Detail})
		}
		for _, m := range found {
			about := m.Host
			if m.Default {
				about = strings.TrimPrefix(about+" · the default one", " · ")
			}
			out = append(out, choice{value: m.Value, title: m.Name, about: about})
		}
		return out
	}
	var shown []choice
	var list *cards.List
	list = cards.NewList(kit.Env, cards.ListSpec{
		Title:   "Microphone",
		Glyph:   t.Glyphs.Session,
		Key:     "pick:microphone",
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Intro: func() []string {
			if len(ask.Intro) > 0 {
				return ask.Intro
			}
			return []string{"The microphone the listener hears you with."}
		},
		Columns: []render.Column{{}, {}, {Flex: 1, Whole: true}},
		Rows: func() [][]string {
			shown = choices()
			cells := make([][]string, len(shown))
			for i, c := range shown {
				cells[i] = []string{kit.Mark(true, c.value == current), c.title, render.Dim(c.about, t)}
			}
			return cells
		},
		Detail: func(i int) []string {
			if list.Shows(2) || shown[i].about == "" {
				return nil
			}
			return []string{shown[i].about}
		},
		Banner: func() string {
			if failure != "" {
				return render.Warm("No microphone could be listed. "+strs.Full(failure), t)
			}
			return ""
		},
		Empty: func() string { return tui.Waiting(loaded, nil, "No microphone was found.") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 {
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: "choose"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				value := "null"
				if shown[i].value != "" {
					value, _ = encode(shown[i].value)
				}
				return tea.Batch(hub.Close(list), ask.Done(map[string]string{ask.Key: value}))
			},
		},
	})
	list.ToggleDetail()
	// The wake word listens on the computer this app runs on, as voice input records there, so its microphones are the ones to pick from, not
	// those of a server the app is connected to on another computer
	read := tui.Async(func() func() tea.Cmd {
		mics, err := voice.Microphones()
		return func() tea.Cmd {
			loaded = true
			switch {
			case err != nil:
				failure = tui.Reason(err)
			default:
				found, failure = mics, ""
			}
			list.Refresh()
			for i, c := range choices() {
				if c.value == current {
					list.Select(i)
				}
			}
			return nil
		}
	})
	return tea.Batch(hub.Push(list), read)
}
