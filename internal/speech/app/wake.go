package app

import (
	"errors"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/proto"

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
)

// wakeRow represents a row on the Wake word page.
type wakeRow struct {
	setting     *configv1.Setting
	phrase      bool
	listener    bool
	recognition bool
	speaking    bool
	advanced    bool
}

// listening caches local wake word listener status computed off the UI thread.
type listening struct {
	// engines lists all listeners returned by sp.Engines.
	engines []speech.Engine
	// standing maps each listener name to its status.
	standing map[string]voice.Standing
	// chosen and automatic are the configured and automatic listeners; known and automated report whether they exist.
	chosen, automatic speech.Engine
	known, automated  bool
	// here is the profile as this computer holds it, nil when it holds none: listeners run here and read their access keys from it.
	here *config.Config
}

// listen checks local wake word listener status using the local profile config.
func listen(sp *speech.Speech, here *config.Config, w *speechv1.Wake) listening {
	l := listening{engines: sp.Engines(here), standing: map[string]voice.Standing{}, here: here}
	l.chosen, l.known = voice.Listener(sp, here, w)
	l.automatic, l.automated = voice.Listener(sp, here, automatic(w))
	for _, e := range append(slices.Clone(l.engines), l.chosen, l.automatic) {
		if _, found := l.standing[e.Name]; !found && e.Name != "" {
			l.standing[e.Name] = voice.EngineStanding(sp, here, w, e)
		}
	}
	return l
}

// of returns the cached status for listener e.
func (l listening) of(e speech.Engine) voice.Standing { return l.standing[e.Name] }

// wakeOptions returns wake word options excluding the main enable switch.
func (p *page) wakeOptions() (shown, behind []*configv1.Setting) {
	return p.section(speechconfig.Wake, speechconfig.WakeEnabled)
}

// wakeRows builds the rows for the Wake word page.
func (p *page) wakeRows() []wakeRow {
	if !p.loaded || p.err != nil {
		return nil
	}
	var rows []wakeRow
	for _, setting := range p.settingsOf(speechconfig.WakeEnabled) {
		rows = append(rows, wakeRow{setting: setting})
	}
	rows = append(rows, wakeRow{phrase: true}, wakeRow{listener: true})
	switch p.wake.Row {
	case voice.AtRecognition:
		rows = append(rows, wakeRow{recognition: true})
	case voice.AtSpeaking:
		rows = append(rows, wakeRow{speaking: true})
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

// wakePage opens the Wake word settings page.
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
				return []string{"Spoken phrase that starts a recording."}
			case row.listener:
				return []string{"Wake word detection engine."}
			case row.recognition:
				return []string{partAbout()[speechconfig.STT]}
			case row.speaking:
				return []string{partAbout()[speechconfig.TTS]}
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
				case row.speaking:
					return p.openPart(speechconfig.TTS)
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
					empty := ""
					return p.setWake(nil, &empty, "Reset wake phrase to default.")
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

// landWake handles enabling the wake word when a required step is missing, focusing the missing row and showing guidance.
func (p *page) landWake(list *cards.List) tea.Cmd {
	if list == nil || p.wake.Available {
		return nil
	}
	// Refresh populates rows on a newly opened list.
	list.Refresh()
	for i, row := range p.wakeRows() {
		switch {
		case p.wake.Row == voice.AtListener && row.listener, p.wake.Row == voice.AtRecognition && row.recognition,
			p.wake.Row == voice.AtSpeaking && row.speaking, p.wake.Row == voice.AtMicrophone && row.setting.GetKey() == speechconfig.WakeInput:
			list.Select(i)
		}
	}
	if p.voice.GetWake().GetEnabled() {
		return p.hub.Say(p.wake.First+" to start listening.", cards.NoteInfo)
	}
	return p.hub.Say(p.wake.First+" first, then enable Listen.", cards.NoteInfo)
}

// listenerFix returns the action needed to unblock the active listener, or nil if it is ready.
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
		return []string{partTitle()[speechconfig.STT], opens, p.partState(speechconfig.STT)}
	case row.speaking:
		return []string{partTitle()[speechconfig.TTS], opens, p.partState(speechconfig.TTS)}
	}
	return p.advancedRow(speechconfig.Wake, speechconfig.WakeEnabled)
}

// elsewhere reports whether the wake word is configured to listen on a different app surface.
func elsewhere(w *speechv1.Wake) bool {
	surface := strings.ToLower(strings.TrimSpace(w.GetSurface()))
	return surface != "" && surface != speechconfig.AutoWake && surface != "tui"
}

// auto reports whether the wake word listener is set to Automatic.
func auto(w *speechv1.Wake) bool {
	return w.GetProvider() == speechconfig.AutoWake
}

// ownPhrase returns the custom wake phrase, or empty if using the default.
func (p *page) ownPhrase() string {
	value := p.options.Setting(speechconfig.WakePhrase).GetValue()
	if value != p.phrase.value {
		p.phrase.value, p.phrase.own = value, plain(value)
	}
	return p.phrase.own
}

// shownPhrase returns the display wake phrase, preserving raw variable references in custom phrases.
func (p *page) shownPhrase() string {
	if own := p.ownPhrase(); own != "" {
		return own
	}
	return p.voice.GetWake().GetPhrase()
}

// setWake updates wake_word.provider, wake_word.phrase, or both through SpeechService.SetWake and notifies listeners.
func (p *page) setWake(provider, phrase *string, note string) tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*speechv1.SetWakeResponse, error) {
		return p.service.SetWake(p.kit.Env.Ctx, &speechv1.SetWakeRequest{
			Profile:  p.profile,
			Provider: provider,
			Phrase:   phrase,
		})
	}, func(reply *speechv1.SetWakeResponse) tea.Cmd {
		changed := map[string]any{}
		if provider != nil {
			changed[speechconfig.WakeProvider] = reply.GetProvider()
		}
		if phrase != nil {
			// The server stores the phrase in its own spelling, which is the one listeners are told.
			if *phrase == "" {
				changed[speechconfig.WakePhrase] = nil
			} else {
				changed[speechconfig.WakePhrase] = reply.GetPhrase()
			}
		}
		return tea.Batch(p.hub.Done(note), p.load(nil), p.follow(changed))
	})
}

// askPhrase prompts for a custom wake phrase; an empty value restores the default.
func (p *page) askPhrase() tea.Cmd {
	help := "Leave empty for hey icebath, or hey <profile> when Routing is enabled."
	var form *cards.Form
	form = cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  "Phrase",
		Fields: []cards.Field{{ID: "value", Label: "Phrase", Help: help, Value: p.ownPhrase(), Select: true}},
		Submit: "Save",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			text := strings.ToLower(strs.Line(values["value"]))
			note := "Reset wake phrase to default."
			if text != "" {
				note = "Wake phrase set to “" + text + "”."
			}
			return tea.Batch(p.hub.Close(form), p.setWake(nil, &text, note))
		},
	})
	return p.hub.Push(form)
}

// listenerRow represents a row in the listener selection list.
type listenerRow struct {
	auto   bool
	engine speech.Engine
}

// automatic returns a copy of wake settings configured for Automatic listener selection.
func automatic(w *speechv1.Wake) *speechv1.Wake {
	copied := proto.Clone(w).(*speechv1.Wake)
	copied.Provider = speechconfig.AutoWake
	return copied
}

// listenersPage opens the wake word listener list, optionally selecting open.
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
			lines := []string{"Automatic listener matching your phrase or model file."}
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
					// Run the same fix step used by the listener detail page.
					if st := p.listenerFix(); st != nil {
						return st.run()
					}
					return nil
				case row.auto:
					engine := speechconfig.AutoWake
					return p.setWake(&engine, nil, "Wake word now uses automatic listener selection.")
				case p.listenerUsable(row.engine):
					engine := row.engine.Name
					return p.setWake(&engine, nil, row.engine.Title+" is now the wake word listener.")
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
	// Select the requested listener when opened from Settings search.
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

// listenerUsable reports whether selecting the listener should activate it immediately.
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

// listenerPage opens the detail page for a wake word listener.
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
				return []string{"Use " + e.Title + " for wake word detection."}
			case st.title == "Install" && e.Fetch != nil:
				return []string{"Download " + e.Title + " onto this computer and show progress."}
			case st.title == "Install":
				return []string{"Install the " + e.Title + " Python extra on this computer and show progress."}
			}
			return []string{"Stored in this computer's keys file, where the listener reads it."}
		},
		Facts: func(i int) []render.Fact {
			switch st := steps[i]; {
			case st.setting != nil:
				return p.options.Facts(st.setting)
			case st.title == "Use", st.title == "Install":
				return nil
			}
			facts := []render.Fact{{Label: "Variable", Value: e.KeyEnv}}
			if e.KeyLink != "" {
				facts = append(facts, render.Fact{Label: "Access keys", Value: e.KeyLink})
			}
			return facts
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
				st := steps[i]
				if st.run != nil {
					return st.run()
				}
				if st.setting != nil {
					return p.options.Change(st.setting)
				}
				return nil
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

// listenerSteps returns the action and setting rows for a listener page.
func (p *page) listenerSteps(e speech.Engine) []step {
	s := p.listen.of(e)
	steps := p.listenerActs(e, s)
	everyday, advanced := p.options.Section(speechconfig.Wake + "." + e.Name)
	for _, setting := range append(everyday, advanced...) {
		steps = append(steps, p.settingStep(e, s, setting))
	}
	return steps
}

// settingStep returns a row for a listener setting, adding a local path picker and marking missing model fixes.
func (p *page) settingStep(e speech.Engine, s voice.Standing, setting *configv1.Setting) step {
	st := step{setting: setting}
	// Listener paths are local to the machine running this app.
	if setting.GetPath() != nil || setting.GetKey() != "" && setting.GetKey() == e.Model {
		st.run = func() tea.Cmd { return p.changePath(setting) }
	}
	// Mark missing model file row as the primary fix action.
	if setting.GetKey() == e.Model && s.State == voice.NeedsModelFile {
		st.fixes, st.verb = true, "change"
	}
	return st
}

// listenerActs returns action rows for a listener page.
func (p *page) listenerActs(e speech.Engine, s voice.Standing) []step {
	t := p.kit.Env.Theme
	w := p.voice.GetWake()
	var steps []step
	if auto(w) || speech.Normal(w.GetProvider()) != e.Name {
		steps = append(steps, step{title: "Use", verb: "use",
			run: func() tea.Cmd {
				engine := e.Name
				return p.setWake(&engine, nil, e.Title+" is now the wake word listener.")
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
	if e.KeyEnv != "" {
		value := ""
		if voice.Keyed(p.listen.here, e) {
			value = "Set"
		}
		steps = append(steps, step{title: "Access key", value: value, verb: "change", fixes: s.State == voice.NeedsAccessKey, run: func() tea.Cmd {
			help := "Saved in this computer's keys file as " + e.KeyEnv + ", where the listener reads it."
			if e.KeyLink != "" {
				help = "Get an access key at " + e.KeyLink + ". " + help
			}
			return p.kit.Ask(p.hub, "Access key", cards.Field{Label: "Access key", Kind: cards.FieldSecret, Help: help}, "Save", func(text string) tea.Cmd {
				return p.keyHere(e.Title, e.KeyEnv, text)
			})
		}})
	}
	return steps
}

// changePath edits a local file or folder path setting, expanding ~ and verifying existence asynchronously.
func (p *page) changePath(setting *configv1.Setting) tea.Cmd {
	kind, what := cards.PathFile, "file"
	if setting.GetPath().GetKind() == configv1.PathKind_PATH_KIND_FOLDER {
		kind, what = cards.PathFolder, "folder"
	}
	var held string
	yaml.Unmarshal([]byte(setting.GetValue()), &held)
	startHint := "starting with / or ~"
	if runtime.GOOS == "windows" {
		startHint = `starting with a drive letter such as C:\ or with ~`
	}
	// written resolves and validates the entered path string.
	written := func(typed string) (string, string) {
		if typed = strings.TrimSpace(typed); typed == "" {
			return "", ""
		}
		if path := fsx.ExpandHome(typed); filepath.IsAbs(path) {
			return filepath.Clean(path), ""
		}
		return "", "Enter an absolute path to the " + what + ", " + startHint + "."
	}
	help := []string{strs.Full(setting.GetDescription())}
	if more := setting.GetHelp(); more != "" {
		help = append(help, strs.Full(more))
	}
	help = append(help, "Absolute path to the "+what+" on this computer, "+startHint+". Tab completes.")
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
				return tea.Batch(p.hub.Close(form), p.write(setting.GetTitle()+" reset to default.", map[string]any{setting.GetKey(): nil}))
			}
			p.hub.Busy("Checking " + what + " path...")
			form.SetBusy(true)
			return tui.Async(func() func() tea.Cmd {
				missing := ""
				switch {
				case kind == cards.PathFolder && !fsx.IsDir(path):
					missing = "Folder not found at " + path + "."
				case kind == cards.PathFile && !fsx.IsFile(path):
					missing = "File not found at " + path + "."
				}
				return func() tea.Cmd {
					form.SetBusy(false)
					if missing != "" {
						p.hub.Quiet()
						form.SetError("path", missing)
						return nil
					}
					return tea.Batch(p.hub.Close(form), p.write(setting.GetTitle()+" set to "+path+".", map[string]any{setting.GetKey(): path}))
				}
			})
		}})
	return p.hub.Push(form)
}

// installHere installs the listener Python extra on this machine and starts wake word detection if enabled.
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

// keyHere saves a listener access key in this computer's keys file for the page profile, where the listener reads it when it starts,
// and reloads the page.
func (p *page) keyHere(title, variable, text string) tea.Cmd {
	name := p.voice.GetProfile()
	p.hub.Busy("Saving key...")
	return tui.Call(p.hub, func() (bool, error) {
		cfg, err := p.sp.Profile(name)
		if err != nil {
			return false, err
		}
		return true, cfg.SaveEnv(variable, strings.TrimSpace(text))
	}, func(bool) tea.Cmd {
		return tea.Batch(p.hub.Done("Saved "+title+" key on this computer."), p.load(nil))
	})
}

// fetch downloads the listener onto this machine and starts wake word detection if enabled.
func (p *page) fetch(e speech.Engine) tea.Cmd {
	w := p.voice.GetWake()
	wake := &speech.Wake{Speech: p.sp, Profile: p.voice.GetProfile(), Phrase: w.GetPhrase(), Settings: w.GetSettings()}
	ctx := p.kit.Env.Ctx
	return p.installJob("Installing "+e.Title, p.wakeOn(w), func(out tui.Output) tui.Outcome {
		if err := e.Fetch(ctx, wake, func(line string) { out.Line(line, tui.TonePlain) }); err != nil {
			return tui.Outcome{Err: errors.New("Failed to install " + e.Title + ": " + strings.TrimSuffix(lang.Reason(err), ".") + ".")}
		}
		return tui.Outcome{Note: e.Title + " installed."}
	})
}

// wakeOn notifies listeners to start wake word detection if enabled.
func (p *page) wakeOn(w *speechv1.Wake) func() tea.Cmd {
	return func() tea.Cmd {
		if !w.GetEnabled() {
			return nil
		}
		return p.follow(map[string]any{speechconfig.WakeEnabled: true})
	}
}

// microphones opens a local microphone picker; an empty selection uses the default device.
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
				about = strings.TrimPrefix(about+" · default", " · ")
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
		Empty: func() string { return tui.Waiting(loaded, nil, "No microphones found.") },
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
	// Wake word detection runs locally on this machine, so list local microphones.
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
				return hub.Fail("Could not list microphones. " + strs.Full(lang.Reason(err)))
			}
			return nil
		}
	})
	pushed := hub.Push(list)
	kit.Emptying(hub, list, ask, current)
	return tea.Batch(pushed, read)
}
