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
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/proto"
)

// wakeRow is one row on the wake word page: an option, the phrase, the listener, Speech to text while the wake word waits for it, or the
// advanced options row.
type wakeRow struct {
	setting     *configv1.Setting
	phrase      bool
	listener    bool
	recognition bool
	advanced    bool
}

// listening reports the state of each wake word listener on this machine for the wake settings from one voice read. load finds it while
// it reads voice, off the UI loop, because the search checks listener builds, files and Python sets on this machine.
type listening struct {
	// engines lists every listener in the order that sp.Engines returns them
	engines []speech.Engine
	// standing maps each listener name to its state
	standing map[string]voice.Standing
	// chosen is the listener that the settings pick, and automatic is the listener that Automatic picks. known and automated report
	// whether a listener with the picked name exists.
	chosen, automatic speech.Engine
	known, automated  bool
}

// listen finds the state of each listener for the wake settings, using the profile config on this machine. It runs off the UI loop.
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

// of returns the listener state that listen found.
func (l listening) of(e speech.Engine) voice.Standing { return l.standing[e.Name] }

// wakeOptions returns the wake word options from the wake section, without the wake switch. shown includes the advanced options while
// they are few, and behind contains them when they are many.
func (p *page) wakeOptions() (shown, behind []*configv1.Setting) {
	return p.section(speechconfig.Wake, speechconfig.WakeEnabled)
}

// wakeRows lists the rows on the wake word page: the switch, the phrase, the listener, Speech to text while the wake word misses that
// step, then the options. The row for a missing step is always on the page.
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

// wakePage opens the wake word page over the first view.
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
				return p.options.Detail(row.setting)
			case row.phrase:
				return []string{"The words you say to start a recording."}
			case row.listener:
				return []string{"Wake word detection engine."}
			case row.recognition:
				return []string{partAbout[speechconfig.STT]}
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

// landWake handles an attempt to turn the wake word on while a step is missing. The wake word stays off, the cursor lands on the row for
// that step, and the note says what to do there first. With the switch already on, the note says that the wake word starts listening
// after that step. The switch and /wake on both call landWake, based on one answer to whether the wake word can listen.
func (p *page) landWake(list *cards.List) tea.Cmd {
	if list == nil || p.wake.Available {
		return nil
	}
	// A freshly opened page has no rows until Refresh reads them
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

// listenerFix returns the step that fixes what stops the listener in effect from listening, whether the settings pick it by name or by
// Automatic. Its row on the wake word page runs that step: install the listener, set its access key or model file, or pick another
// listener. It returns nil while the listener can listen.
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

// elsewhere reports whether the wake settings make the wake word listen somewhere other than this app.
func elsewhere(w *speechv1.Wake) bool {
	surface := strings.ToLower(strings.TrimSpace(w.GetSurface()))
	return surface != "" && surface != speechconfig.AutoWake && surface != "tui"
}

// auto reports whether the wake settings leave the listener to the automatic choice.
func auto(w *speechv1.Wake) bool {
	return w.GetProvider() == speechconfig.AutoWake
}

// ownPhrase returns the phrase that the profile set, or an empty string while the profile keeps the default. It decodes the setting value
// once for each new value.
func (p *page) ownPhrase() string {
	value := p.options.Setting(speechconfig.WakePhrase).GetValue()
	if value != p.phrase.value {
		p.phrase.value, p.phrase.own = value, plain(value)
	}
	return p.phrase.own
}

// shownPhrase returns the phrase that the page rows show: the profile phrase verbatim, including every ${NAME} in it, otherwise the
// default phrase from icebath, which has no variables.
func (p *page) shownPhrase() string {
	if own := p.ownPhrase(); own != "" {
		return own
	}
	return p.voice.GetWake().GetPhrase()
}

// askPhrase asks for the wake phrase. An empty phrase restores the default phrase from icebath.
func (p *page) askPhrase() tea.Cmd {
	help := "Empty listens for hey icebath, or hey and the profile's name while Routing is on."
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

// listenerRow is one row in the listener list: the automatic choice, or a listener.
type listenerRow struct {
	auto   bool
	engine speech.Engine
}

// automatic returns a copy of the wake settings that picks the listener automatically.
func automatic(w *speechv1.Wake) *speechv1.Wake {
	copied := proto.Clone(w).(*speechv1.Wake)
	copied.Provider = speechconfig.AutoWake
	return copied
}

// listenersPage opens the listeners: Automatic, then each listener with its status, and a mark on the active listener. Enter uses a ready
// listener, otherwise opens its page. When open is set, the cursor starts on the listener with that name.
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
			lines := []string{"A listener that hears any phrase, or the listener that has your model file."}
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
		Empty: func() string { return "No listeners yet." },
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
					// Automatic fixes the missing step for its listener with the same step that the listener page uses
					if st := p.listenerFix(); st != nil {
						return st.run()
					}
					return nil
				case row.auto:
					return p.write("The wake word now uses the listener that suits your phrase.",
						map[string]any{speechconfig.WakeProvider: speechconfig.AutoWake})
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
	// A Settings search that found a listener opens the listeners with its name in open, so the cursor moves to that listener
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

// listenerUsable reports whether Enter on a listener uses it: the listener can listen and the settings do not already select it by name.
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

// listenerPage opens a listener page: use, install, the access key, then the listener settings.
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
				return p.options.Detail(st.setting)
			case st.title == "Use":
				return []string{"Use " + e.Title + " to hear the wake phrase."}
			case st.title == "Install" && e.Fetch != nil:
				return []string{"Download " + e.Title + " onto this computer, and show how it goes."}
			case st.title == "Install":
				return []string{"Install the " + e.Title + " Python set on this computer, and show how it goes."}
			}
			return []string{"Stored in your keys file. Picovoice offers free access keys."}
		},
		Facts: func(i int) []render.Fact {
			switch st := steps[i]; {
			case st.setting != nil:
				return p.options.Facts(st.setting)
			case st.title == "Use", st.title == "Install":
				return nil
			}
			return []render.Fact{{Label: "Variable", Value: speechconfig.AccessKeyEnv}, {Label: "API keys", Value: "https://console.picovoice.ai"}}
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

// listenerSteps lists the current rows on a listener page: its actions, then the listener settings.
func (p *page) listenerSteps(e speech.Engine) []step {
	s := p.listen.of(e)
	steps := p.listenerActs(e, s)
	everyday, advanced := p.options.Section(speechconfig.Wake + "." + e.Name)
	for _, setting := range append(everyday, advanced...) {
		steps = append(steps, p.settingStep(e, s, setting))
	}
	return steps
}

// settingStep returns the row for a listener setting. A file or folder setting opens a path form that checks this computer. When the
// listener misses its model file, the model setting row becomes the fix step.
func (p *page) settingStep(e speech.Engine, s voice.Standing, setting *configv1.Setting) step {
	st := step{setting: setting}
	// The listener reads its files and folders where the wake word listens, on the computer that runs this app, so the form checks the
	// path here
	if setting.GetPath() != nil {
		st.run = func() tea.Cmd { return p.changePath(setting) }
	}
	// A missing model file makes this row the fix step, which the Listener row on the wake word page runs
	if setting.GetKey() == e.Model && s.State == voice.NeedsModelFile {
		st.fixes, st.verb = true, "change"
	}
	return st
}

// listenerActs lists the action rows for a listener page in its current state: use, install and set the access key.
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
		value := ""
		if strings.TrimSpace(w.GetAccessKey()) != "" {
			value = "Set"
		}
		steps = append(steps, step{title: "Access key", value: value, verb: "change", fixes: s.State == voice.NeedsAccessKey, run: func() tea.Cmd {
			help := "Get a free access key at https://console.picovoice.ai. Saved in your keys file as " + speechconfig.AccessKeyEnv + "."
			return p.kit.Ask(p.hub, "Access key", cards.Field{Label: "Access key", Kind: cards.FieldSecret, Help: help}, "Save", func(text string) tea.Cmd {
				return p.putKey(e.Title, speechconfig.AccessKeyEnv, text)
			})
		}})
	}
	return steps
}

// changePath changes a listener setting that stores a file or folder path. The listener reads the path on the computer that runs this app,
// so the form resolves it here, expands a leading ~ to the home folder on this computer, and saves the full path only when the file or
// folder exists, regardless of the computer that stores the settings. An empty value restores the default. The form checks the text when
// the user sends it. The existence check runs off the UI loop, and the form waits meanwhile and shows an error under its field when the
// path is missing.
func (p *page) changePath(setting *configv1.Setting) tea.Cmd {
	kind, what := cards.PathFile, "file"
	if setting.GetPath().GetKind() == configv1.PathKind_PATH_KIND_FOLDER {
		kind, what = cards.PathFolder, "folder"
	}
	var held string
	yaml.Unmarshal([]byte(setting.GetValue()), &held)
	// written returns the full path for the typed text on this computer, or a message that explains the problem with the text
	written := func(typed string) (string, string) {
		if typed = strings.TrimSpace(typed); typed == "" {
			return "", ""
		}
		if path := fsx.ExpandHome(typed); filepath.IsAbs(path) {
			return filepath.Clean(path), ""
		}
		return "", "Enter the absolute path to the " + what + ", starting with / or ~."
	}
	help := []string{strs.Full(setting.GetDescription())}
	if more := setting.GetHelp(); more != "" {
		help = append(help, strs.Full(more))
	}
	help = append(help, "The absolute path to the "+what+" on this computer, starting with / or ~. Tab completes it.")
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
			p.hub.Busy("Looking for the " + what + "...")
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

// installHere installs the listener Python set on the computer that runs this app, where the wake word listens and where icebath looks for
// the listener. That computer can differ from a connected server computer. A job page shows the steps, and when the wake word is on, it
// starts after the install.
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

// fetch installs a listener by downloading it onto this computer, with the steps on a job page. When the wake word is on, it starts after
// the install.
func (p *page) fetch(e speech.Engine) tea.Cmd {
	w := p.voice.GetWake()
	wake := &speech.Wake{Speech: p.sp, Profile: p.voice.GetProfile(), Phrase: w.GetPhrase(), Settings: w.GetSettings()}
	ctx := p.kit.Env.Ctx
	return p.installJob("Installing "+e.Title, p.wakeOn(w), func(out tui.Output) tui.Outcome {
		if err := e.Fetch(ctx, wake, func(line string) { out.Line(line, tui.TonePlain) }); err != nil {
			return tui.Outcome{Err: errors.New(e.Title + " was not installed. The error was: " + strings.TrimSuffix(lang.Reason(err), ".") + ".")}
		}
		return tui.Outcome{Note: e.Title + " is installed."}
	})
}

// wakeOn returns the command that starts the wake word after its listener installs, when the wake word is on.
func (p *page) wakeOn(w *speechv1.Wake) func() tea.Cmd {
	return func() tea.Cmd {
		if !w.GetEnabled() {
			return nil
		}
		return p.follow(map[string]any{speechconfig.WakeEnabled: true})
	}
}

// microphones opens a picker for the microphones on this computer and returns the picked microphone by name. The empty key leaves the
// setting unset, which listens on the default microphone.
func microphones(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
	t := kit.Env.Theme
	var found []voice.Microphone
	loaded := false
	current := plain(ask.Values[ask.Key])
	type choice struct{ value, title, about string }
	choices := func() []choice {
		var out []choice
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
			return []string{"Microphone used for wake word detection."}
		},
		Columns: []render.Column{{}, {Flex: 1, Rank: render.Stays}},
		Rows: func() [][]string {
			shown = choices()
			cells := make([][]string, len(shown))
			for i, c := range shown {
				cells[i] = []string{kit.Mark(true, c.value == current), c.title}
			}
			return cells
		},
		Detail: func(i int) []string {
			if shown[i].about == "" {
				return nil
			}
			return []string{shown[i].about}
		},
		Empty: func() string { return tui.Waiting(loaded, nil, "No microphones yet.") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 {
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: "choose"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				value, _ := encode(shown[i].value)
				return tea.Batch(hub.Close(list), ask.Done(map[string]string{ask.Key: value}))
			},
		},
	})
	list.ToggleDetail()
	// The wake word listens on the computer that runs this app, like voice input recording, so the picker lists microphones on this
	// computer and not on a connected server computer
	read := tui.Async(func() func() tea.Cmd {
		mics, err := voice.Microphones()
		return func() tea.Cmd {
			loaded = true
			if err == nil {
				found = mics
			}
			list.Refresh()
			for i, c := range choices() {
				if c.value == current {
					list.Select(i)
				}
			}
			if err != nil {
				return hub.Fail("No microphone could be listed. " + strs.Full(lang.Reason(err)))
			}
			return nil
		}
	})
	pushed := hub.Push(list)
	kit.Emptying(hub, list, ask, current)
	return tea.Batch(pushed, read)
}
