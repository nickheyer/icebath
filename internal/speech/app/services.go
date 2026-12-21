package app

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	packagesapp "github.com/nickheyer/icebath/v2/internal/packages/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	packagesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/packages/v1"
	speechv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// kind describes a Voice subsection (speech to text, text to speech or live voice) and its services.
type kind struct {
	part, title, about string
	// choice is the setting key for the selected service, and enabled is the toggle key if any.
	choice, enabled string
	// does is the active-state verb phrase appended after a service name.
	does string
	// table is the custom programs setting key, or empty if custom programs are unsupported. program is the description suffix for
	// custom commands.
	table, program string
	kind           speechv1.Kind
	// auto places Automatic first in the list, automatic is the value that chooses it, and first describes what it picks.
	auto             bool
	automatic, first string
	// leave lists subsection settings displayed elsewhere.
	leave []string
}

var (
	recognizers = kind{part: speechconfig.STT, title: "Speech to text", about: "Service used for speech recognition.",
		choice: speechconfig.STTProvider, enabled: speechconfig.STTEnabled, does: "transcribes speech", table: speechconfig.STTCommands,
		program: "turns a recording into text", kind: speechv1.Kind_KIND_RECOGNIZER, auto: true, automatic: speechconfig.AutoRecognizer,
		first: "First ready service, preferring local engines.", leave: []string{speechconfig.STTEnabled, speechconfig.LocalCommand}}
	voices = kind{part: speechconfig.TTS, title: "Text to speech", about: "Voice that reads replies aloud.", choice: speechconfig.TTSProvider,
		does: "reads replies aloud", table: speechconfig.TTSCommands, program: "reads text aloud", kind: speechv1.Kind_KIND_VOICE, auto: true,
		automatic: speechconfig.AutoVoice, first: "First ready voice, preferring local engines.",
		leave: []string{speechconfig.PluginVoice, speechconfig.PluginModel, speechconfig.OutputFormat}}
	talkers = kind{part: speechconfig.Live, title: "Live voice", about: "A voice model that talks and passes work to the agent.",
		choice: speechconfig.LiveService, does: "holds live voice sessions", kind: speechv1.Kind_KIND_TALKER, auto: true,
		automatic: speechconfig.AutoLive, first: "First ready live voice service."}
)

// everyProgram lists settings shown on every custom text-to-speech program page.
var everyProgram = []string{speechconfig.PluginVoice, speechconfig.PluginModel, speechconfig.OutputFormat}

// serviceRow represents a row on a subsection page.
type serviceRow struct {
	setting  *configv1.Setting
	service  *speechv1.Service
	auto     bool
	add      bool
	advanced bool
}

// offered returns the services for k from the last read.
func (p *page) offered(k kind) []*speechv1.Service {
	switch k.kind {
	case speechv1.Kind_KIND_RECOGNIZER:
		return p.services.GetRecognizers()
	case speechv1.Kind_KIND_TALKER:
		return p.services.GetTalkers()
	}
	return p.services.GetVoices()
}

// automatic returns the service Automatic resolves to for k from the last read, or empty when none is ready.
func (p *page) automatic(k kind) string {
	switch k.kind {
	case speechv1.Kind_KIND_RECOGNIZER:
		return p.services.GetAutomatic()
	case speechv1.Kind_KIND_TALKER:
		return p.services.GetTalking()
	}
	return p.services.GetSpeaking()
}

// find returns the service matching name from the last read, or nil if not found.
func (p *page) find(k kind, name string) *speechv1.Service {
	for _, s := range p.offered(k) {
		if s.GetName() == name {
			return s
		}
	}
	return nil
}

// chosen returns the selected service name, or empty when Automatic is selected.
func (p *page) chosen(k kind) string {
	switch k.kind {
	case speechv1.Kind_KIND_RECOGNIZER:
		return p.services.GetRecognizer()
	case speechv1.Kind_KIND_TALKER:
		return p.services.GetTalker()
	}
	return p.services.GetVoice()
}

// partOptions returns subsection options excluding settings shown elsewhere.
func (p *page) partOptions(k kind) (shown, behind []*configv1.Setting) {
	return p.section(k.part, k.leave...)
}

// headings defines the display order of service groups.
var headings = sync.OnceValue(func() map[string]int { return map[string]int{"On this computer": 0, "Online": 1, "Your commands": 2} })

// heading returns the group heading for a service.
func heading(s *speechv1.Service) string {
	switch {
	case s.GetProgram():
		return "Your commands"
	case s.GetLocal():
		return "On this computer"
	}
	return "Online"
}

// partRows returns the rows for a subsection page.
func (p *page) partRows(k kind) []serviceRow {
	if !p.loaded || p.err != nil {
		return nil
	}
	var rows []serviceRow
	if setting := p.options.Setting(k.enabled); setting != nil {
		rows = append(rows, serviceRow{setting: setting})
	}
	if k.auto {
		rows = append(rows, serviceRow{auto: true})
	}
	// Services are already sorted into heading order on load.
	for _, s := range p.offered(k) {
		rows = append(rows, serviceRow{service: s})
	}
	if k.table != "" {
		rows = append(rows, serviceRow{add: true})
	}
	shown, behind := p.partOptions(k)
	for _, setting := range shown {
		rows = append(rows, serviceRow{setting: setting})
	}
	if len(behind) > 0 {
		rows = append(rows, serviceRow{advanced: true})
	}
	return rows
}

// servicesPage opens a subsection page.
func (p *page) servicesPage(k kind) tea.Cmd {
	t := p.kit.Env.Theme
	var shown []serviceRow
	var list *cards.List
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   k.title,
		Glyph:   t.Glyphs.Session,
		Key:     "voice:" + k.part,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro:   func() []string { return []string{k.about} },
		Columns: configapp.Columns,
		Rows: func() [][]string {
			shown = p.partRows(k)
			cells := make([][]string, len(shown))
			for i, row := range shown {
				cells[i] = p.serviceCells(k, row)
			}
			return cells
		},
		Group: func(i int) string {
			switch row := shown[i]; {
			case row.service != nil:
				return heading(row.service)
			case row.add:
				return "Your commands"
			case row.auto || row.setting != nil && row.setting.GetKey() == k.enabled:
				return ""
			}
			return "Options"
		},
		Words: func(i int) string {
			if s := shown[i].service; s != nil {
				return s.GetName() + " " + s.GetAbout() + " " + s.GetSetup().GetBadge()
			}
			return ""
		},
		Detail: func(i int) []string { return p.serviceDetail(k, shown[i]) },
		Facts:  func(i int) []render.Fact { return p.options.Facts(shown[i].setting) },
		Empty:  func() string { return tui.Waiting(p.loaded, p.err, "") },
		Free:   map[string]bool{"hub.add": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return adding(k)
			}
			return p.serviceHints(k, shown[i])
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				switch row := shown[i]; {
				case row.setting != nil:
					return p.options.Change(row.setting)
				case row.auto:
					if p.chosen(k) == "" {
						return nil
					}
					return p.choose(k, "", k.title+" now uses the first ready service.")
				case row.service != nil && p.usable(k, row.service):
					return p.use(k, row.service)
				case row.service != nil:
					return p.servicePage(k, row.service.GetName())
				case row.add:
					return p.addProgram(k, list)
				}
				return p.advanced(k.part, k.leave...)
			},
			"hub.edit": func(_ *cards.List, i int) tea.Cmd {
				if s := shown[i].service; s != nil {
					return p.servicePage(k, s.GetName())
				}
				return nil
			},
			"hub.add": func(*cards.List, int) tea.Cmd {
				if k.table == "" {
					return nil
				}
				return p.addProgram(k, list)
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				switch row := shown[i]; {
				case row.setting != nil:
					return p.options.Reset(l, row.setting)
				case row.service.GetProgram():
					return p.removeProgram(k, l, row.service.GetName())
				}
				return nil
			},
		},
	})
	list.ToggleDetail()
	p.watch(list)
	return p.hub.Push(list)
}

// usable reports whether selecting the service should activate it immediately.
func (p *page) usable(k kind, s *speechv1.Service) bool {
	return s.GetReady() && s.GetName() != p.chosen(k)
}

// use selects the service as active.
func (p *page) use(k kind, s *speechv1.Service) tea.Cmd {
	return p.choose(k, s.GetName(), s.GetTitle()+" now "+k.does+".")
}

// choose selects service (or Automatic when empty) for k through SpeechService.Choose and notifies listeners.
func (p *page) choose(k kind, service, note string) tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*speechv1.ChooseResponse, error) {
		return p.service.Choose(p.kit.Env.Ctx, &speechv1.ChooseRequest{
			Profile: p.profile,
			Kind:    k.kind,
			Service: service,
		})
	}, func(reply *speechv1.ChooseResponse) tea.Cmd {
		chosen := cmp.Or(reply.GetService(), k.automatic)
		return tea.Batch(p.hub.Done(note), p.load(nil), p.follow(map[string]any{k.choice: chosen}))
	})
}

func (p *page) serviceCells(k kind, row serviceRow) []string {
	t := p.kit.Env.Theme
	opens := render.Dim(t.Glyphs.Forward, t)
	switch {
	case row.setting != nil:
		return p.options.Cells(row.setting)
	case row.auto:
		chosen := p.chosen(k) == ""
		mark := p.kit.Mark(true, chosen)
		auto := p.find(k, p.automatic(k))
		switch {
		case auto == nil:
			return []string{"Automatic", mark, render.Warm("None ready", t)}
		case chosen:
			return []string{"Automatic", mark, render.Good("In use", t) + " · " + auto.GetTitle()}
		}
		return []string{"Automatic", mark, auto.GetTitle()}
	case row.service != nil:
		s := row.service
		return []string{s.GetTitle(), p.kit.Mark(true, s.GetName() == p.chosen(k)), p.stateWords(s.GetState(), s.GetHindrance() != nil)}
	case row.add:
		return []string{"Add", opens, ""}
	}
	return p.advancedRow(k.part, k.leave...)
}

// serviceDetail returns detail lines for a service row, including missing build or setup notes.
func (p *page) serviceDetail(k kind, row serviceRow) []string {
	switch {
	case row.setting != nil:
		return p.options.Detail(row.setting)
	case row.auto:
		return []string{k.first}
	case row.add:
		return []string{"Custom command that " + k.program + "."}
	case row.advanced:
		return []string{"Advanced " + strings.ToLower(k.title) + " settings."}
	}
	s := row.service
	lines := []string{s.GetAbout() + "."}
	if badge := s.GetSetup().GetBadge(); badge != "" {
		lines[0] = s.GetAbout() + ", " + strings.TrimPrefix(strings.TrimPrefix(badge, "recommended · "), "★ ") + "."
	}
	switch s.GetHindrance().GetLack() {
	case speechv1.Lack_LACK_BUILD, speechv1.Lack_LACK_SETUP:
		lines = append(lines, render.Warm(strs.Full(s.GetMissing()), p.kit.Env.Theme))
	}
	return lines
}

// adding returns the hint for adding a custom program, or none where k takes no custom programs.
func adding(k kind) []wm.Hint {
	if k.table == "" {
		return nil
	}
	return []wm.Hint{{Action: "hub.add", Label: "add"}}
}

func (p *page) serviceHints(k kind, row serviceRow) []wm.Hint {
	add := adding(k)
	switch {
	case row.setting != nil:
		return p.options.Hints(row.setting)
	case row.auto && p.chosen(k) != "":
		return append([]wm.Hint{{Action: "hub.use", Label: "use"}}, add...)
	case row.auto:
		return add
	case row.service != nil:
		hints := []wm.Hint{{Action: "hub.use", Label: "open"}}
		if p.usable(k, row.service) {
			hints = []wm.Hint{{Action: "hub.use", Label: "use"}, {Action: "hub.edit", Label: "open"}}
		}
		if row.service.GetProgram() {
			hints = append(hints, wm.Hint{Action: "hub.remove", Label: "remove"})
		}
		return append(hints, add...)
	case row.add:
		return []wm.Hint{{Action: "hub.use", Label: "add"}}
	}
	return []wm.Hint{{Action: "hub.use", Label: "open"}}
}

// step is one action row on a service page.
type step struct {
	title, value string
	verb         string
	setting      *configv1.Setting
	// opens marks rows that open a subpage; advanced marks the Advanced options row.
	opens, advanced bool
	// fixes marks the primary remediation step for a blocked wake listener.
	fixes bool
	run   func() tea.Cmd
}

// serviceSteps builds the action and setting rows for a service page.
func (p *page) serviceSteps(k kind, name string) []step {
	t := p.kit.Env.Theme
	s := p.find(k, name)
	if s == nil {
		return nil
	}
	setup := s.GetSetup()
	var steps []step
	if name != p.chosen(k) {
		steps = append(steps, step{title: "Use", verb: "use", run: func() tea.Cmd { return p.use(k, s) }})
	}
	if s.GetHindrance().GetLack() == speechv1.Lack_LACK_INSTALL {
		steps = append(steps, step{title: "Install", value: render.Warm(speech.NotInstalled, t), verb: "install",
			run: func() tea.Cmd { return p.install(s.GetTitle(), setup.GetExtra()) }})
	}
	picked := map[string]bool{}
	for _, c := range s.GetChoices() {
		picked[c.GetSetting()] = true
		value := c.GetValue()
		if setting := p.options.Setting(c.GetSetting()); setting != nil {
			value = setting.GetShown()
		}
		steps = append(steps, step{title: cmp.Or(c.GetTitle(), "Model"), value: value, verb: "change", run: func() tea.Cmd { return p.pickValue(k, s, c) }})
	}
	if keys := setup.GetKeys(); len(keys) > 0 {
		value := ""
		if len(setup.GetSet()) > 0 {
			value = "Set"
		}
		steps = append(steps, step{title: "API key", value: value, verb: "change", run: func() tea.Cmd { return p.askKey(s, keys[0], setup.GetLink()) }})
	}
	if setup.GetSignIn() != "" {
		steps = append(steps, step{title: "Sign in", opens: true, verb: "open", run: func() tea.Cmd { return p.signIn(setup) }})
	}
	// Include service-specific settings excluding fields already shown as choice rows above.
	leave := slices.Sorted(maps.Keys(picked))
	options := func() (everyday, advanced []*configv1.Setting) {
		if section := s.GetSection(); section != "" {
			everyday, advanced = p.options.Own(section, leave...)
		}
		own := slices.DeleteFunc(p.settingsOf(s.GetSettings()...), func(setting *configv1.Setting) bool { return picked[setting.GetKey()] })
		return append(everyday, own...), advanced
	}
	everyday, advanced := options()
	rare := func() []*configv1.Setting {
		_, advanced := options()
		return advanced
	}
	// Place advanced options behind an Advanced row when there are many.
	cells, open, apart := p.options.AdvancedOf("voice:"+k.part+":"+name+":advanced", s.GetTitle(), everyday, rare)
	if !apart {
		everyday = append(everyday, advanced...)
	}
	for _, setting := range everyday {
		steps = append(steps, step{setting: setting})
	}
	if apart {
		steps = append(steps, step{title: "Advanced", value: cells[2], verb: "open", opens: true, advanced: true, run: open})
	}
	return steps
}

// servicePage opens a service detail page, or a custom program page for user commands.
func (p *page) servicePage(k kind, name string) tea.Cmd {
	s := p.find(k, name)
	if s == nil {
		return nil
	}
	if s.GetProgram() {
		return p.programPage(k, name)
	}
	t := p.kit.Env.Theme
	var steps []step
	var view *cards.List
	view = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   s.GetTitle(),
		Glyph:   t.Glyphs.Session,
		Key:     "voice:" + k.part + ":" + name,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro:   func() []string { return p.serviceState(k, name) },
		Columns: configapp.Columns,
		Rows: func() [][]string {
			steps = p.serviceSteps(k, name)
			cells := make([][]string, len(steps))
			for i, st := range steps {
				cells[i] = p.stepCells(st)
			}
			return cells
		},
		Group: func(i int) string {
			if steps[i].setting != nil || steps[i].advanced {
				return "Options"
			}
			return ""
		},
		Detail: func(i int) []string {
			switch st := steps[i]; {
			case st.setting != nil:
				return p.options.Detail(st.setting)
			case st.advanced:
				return []string{"Advanced " + s.GetTitle() + " settings."}
			}
			return p.stepDetail(k, s, steps[i])
		},
		Facts: func(i int) []render.Fact {
			if steps[i].title == "API key" {
				setup := s.GetSetup()
				return []render.Fact{{Label: "Variable", Value: strs.First(setup.GetKeys())}, {Label: "API keys", Value: setup.GetLink()}}
			}
			return p.options.Facts(steps[i].setting)
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "Service "+s.GetTitle()+" not found.") },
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

// stepCells formats a step row for display.
func (p *page) stepCells(st step) []string {
	t := p.kit.Env.Theme
	if st.setting != nil {
		return p.options.Cells(st.setting)
	}
	mark := ""
	if st.opens {
		mark = render.Dim(t.Glyphs.Forward, t)
	}
	return []string{st.title, mark, st.value}
}

// serviceState returns the status summary line for a service page.
func (p *page) serviceState(k kind, name string) []string {
	s := p.find(k, name)
	t := p.kit.Env.Theme
	switch {
	case s == nil:
		return nil
	case s.GetHindrance() != nil:
		return []string{render.Warm(strs.Full(s.GetHindrance().GetCause()), t)}
	case s.GetInUse():
		return []string{"This service " + k.does + "."}
	case s.GetState() == speech.Free:
		return []string{"Ready to use, free."}
	}
	return []string{"Ready to use."}
}

// stepDetail returns the detail description for an action row on a service page.
func (p *page) stepDetail(k kind, s *speechv1.Service, st step) []string {
	switch st.title {
	case "Use":
		return []string{"Use " + s.GetTitle() + " for " + strings.ToLower(k.title) + "."}
	case "Install":
		return []string{"Download " + s.GetTitle() + " onto the server host and show progress."}
	case "API key":
		return []string{"Stored in your keys file."}
	case "Sign in":
		return []string{"Use your provider account instead of an API key."}
	}
	return []string{"Select the " + strings.ToLower(st.title) + " for " + s.GetTitle() + "."}
}

// typeOwn is the choice ID for manual value entry.
const typeOwn = "\x00"

// signIn opens the Providers screen for the service's sign-in provider.
func (p *page) signIn(setup *speechv1.Setup) tea.Cmd {
	if name := setup.GetSignInProvider(); name != "" {
		return p.kit.Open(providerapp.Screen, profile.Join(p.profile, providerapp.LoginsOf+name))
	}
	return p.kit.Open(providerapp.Screen, profile.Join(p.profile, ""))
}

// pickValue loads available choices for c and opens a picker with a manual entry option.
func (p *page) pickValue(k kind, s *speechv1.Service, c *speechv1.Choice) tea.Cmd {
	title := cmp.Or(c.GetTitle(), "Model")
	keep := func(value string) tea.Cmd {
		return p.write(s.GetTitle()+" "+strings.ToLower(title)+" is now "+value+".", map[string]any{c.GetSetting(): value})
	}
	note := p.hub.Busy("Loading " + strings.ToLower(title) + " options...")
	asked := p.hub.Top()
	return tui.Async(func() func() tea.Cmd {
		reply, err := p.service.Values(p.kit.Env.Ctx, &speechv1.ValuesRequest{Profile: p.profile, Kind: k.kind, Service: s.GetName(), Setting: c.GetSetting()})
		return func() tea.Cmd {
			p.hub.Over(note)
			// Skip opening the picker if the user navigated away while loading.
			if p.hub.Top() != asked {
				return nil
			}
			var choices []tui.Choice
			for _, v := range reply.GetValues() {
				detail := v.GetAbout()
				if v.GetTitle() != "" && v.GetTitle() != v.GetValue() {
					detail = strings.TrimPrefix(v.GetValue()+" · "+detail, " · ")
				}
				choices = append(choices, tui.Choice{ID: v.GetValue(), Title: cmp.Or(v.GetTitle(), v.GetValue()), Detail: strings.TrimSuffix(detail, " · ")})
			}
			// Show an error toast if loading failed, while keeping the manual entry option.
			var failed tea.Cmd
			switch {
			case err != nil:
				failed = p.hub.Fail("Could not load options. " + strs.Full(lang.Reason(err)))
			case reply.GetError() != "":
				failed = p.hub.Fail("Could not load options. " + strs.Full(reply.GetError()))
			}
			choices = append(choices, tui.Choice{ID: typeOwn, Title: "Type a name"})
			intro := []string{c.GetAbout()}
			return tea.Batch(failed, p.kit.PickFrom(p.hub, title, intro, "choose", choices, c.GetValue(), func(choice tui.Choice) tea.Cmd {
				if choice.ID != typeOwn {
					return keep(choice.ID)
				}
				field := cards.Field{Label: title, Value: c.GetValue(), Select: true, Help: "Identifier expected by " + s.GetTitle() + "."}
				return p.kit.Ask(p.hub, title, field, "Save", keep)
			}))
		}
	})
}

// askKey prompts for the service API key and saves it in the profile keys file.
func (p *page) askKey(s *speechv1.Service, variable, link string) tea.Cmd {
	help := "Saved in your keys file as " + variable + "."
	if link != "" {
		help = "Get a key at " + link + ". " + help
	}
	return p.kit.Ask(p.hub, "API key", cards.Field{Label: "API key", Kind: cards.FieldSecret, Help: help}, "Save", func(text string) tea.Cmd {
		return p.putKey(s.GetTitle(), variable, text)
	})
}

// putKey stores a key in the profile keys file and reloads the page.
func (p *page) putKey(title, variable, text string) tea.Cmd {
	p.hub.Busy("Saving key...")
	return tui.Call(p.hub, func() (*configv1.PutResponse, error) {
		return p.settings.Put(p.kit.Env.Ctx, &configv1.PutRequest{Key: variable, Value: text, Profile: p.profile})
	}, func(*configv1.PutResponse) tea.Cmd {
		return tea.Batch(p.hub.Done("Saved "+title+" key."), p.load(nil))
	})
}

// install installs an icebath Python extra on the server host and reloads the page on completion.
func (p *page) install(title, extra string) tea.Cmd {
	terminal := packagesapp.Terminal(p.kit)
	return p.installJob("Installing "+title, nil, func(out tui.Output) tui.Outcome {
		stream, err := p.packages.Install(p.kit.Env.Ctx, &packagesv1.InstallRequest{Profile: p.profile, Terminal: terminal, Names: []string{extra}})
		if err != nil {
			return tui.Outcome{Err: err}
		}
		return packagesapp.Follow(out, stream)
	})
}

// installJob runs an install task in a job view and triggers then on success.
func (p *page) installJob(title string, then func() tea.Cmd, run func(out tui.Output) tui.Outcome) tea.Cmd {
	worked := false
	return p.kit.Job(p.hub, title, func(out tui.Output) tui.Outcome {
		outcome := run(out)
		worked = outcome.Err == nil && !outcome.Problems
		return outcome
	}, func() tea.Cmd {
		if worked && then != nil {
			return tea.Batch(p.load(nil), then())
		}
		return p.load(nil)
	})
}
