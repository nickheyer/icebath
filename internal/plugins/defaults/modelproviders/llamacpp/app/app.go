// The Local models page: the models that this computer runs with llama.cpp, the most downloaded Hugging Face models with the reason each
// fits here or not, the models in memory, the engine and the server, downloads and their progress, other model servers, and the area
// options
package app

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	packagesapp "github.com/nickheyer/icebath/v2/internal/packages/app"
	llamacppconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	llamacpppackages "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/packages"
	"github.com/nickheyer/icebath/v2/internal/profile"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	llamacppv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/llamacpp/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/llamacpp/v1/llamacppv1connect"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen key and provider subpage title for llama.cpp
const (
	Screen    = "llamacpp"
	PageTitle = "Models & engine"
)

// How often the page reads the models again while it shows: every little while, and often while a job runs or a model loads
const (
	idleEvery = 4 * time.Second
	busyEvery = time.Second
)

// How long a job that ended stays on the page
const endedShown = 10 * time.Minute

// The page group headings
const (
	computerGroup = "This computer"
	engineGroup   = "Engine"
	memoryGroup   = "In memory"
	jobsGroup     = "Jobs"
	modelsGroup   = "On this computer"
	catalogGroup  = "Hugging Face"
	moreGroup     = "Find more"
	optionsGroup  = "Options"
)

func Register(connectors *providerapp.Registry) {
	connectors.Register(connector{})
}

type connector struct{}

func (connector) Connectors(conn *connect.Client) []providerapp.Connector {
	service := llamacppv1connect.NewLocalModelsServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	return []providerapp.Connector{{
		Spec: llamacppconfig.Name,
		Pages: []providerapp.Page{{
			Title: PageTitle,
			About: "Download models, manage memory and configure llama.cpp",
			Keys:  []string{llamacppconfig.Key + "."},
			Open: func(kit *tui.Kit, hub *cards.Hub, name string, _ *providerv1.Provider) tea.Cmd {
				return (&page{kit: kit, service: service, settings: settings, profile: name}).openIn(hub)
			},
		}},
	}}
}

type page struct {
	kit      *tui.Kit
	service  llamacppv1connect.LocalModelsServiceClient
	settings configv1connect.ConfigServiceClient
	profile  string
	hub      *cards.Hub
	list     *cards.List
	options  *configapp.Rows
	// overview and fits are the local model state and the catalog fits from the last read
	overview *llamacppv1.OverviewResponse
	fits     []*llamacppv1.Fit
	loaded   bool
	err      error
	// rows has the rows from the last build, and shown has the cells last passed to the list. The list gets the same shown value again
	// while the cells stay equal
	rows  []row
	shown [][]string
	// The page reads itself again every little while it shows
	watching bool
}

// row is a page row: its group, title, value and about text, the lines and facts under it, and the verb and action it runs. Otherwise it
// is an area option, or the advanced options row
type row struct {
	group, title, value, about string
	detail                     []string
	facts                      []render.Fact
	verb                       string
	run                        func(l *cards.List) tea.Cmd
	setting                    *configv1.Setting
	advanced                   bool
}

func (p *page) open() tea.Cmd {
	return p.openIn(nil)
}

func (p *page) openIn(hub *cards.Hub) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   llamacppconfig.Title,
		Glyph:   t.Glyphs.Models,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: configapp.Columns,
		Rows: func() [][]string {
			rows := p.order()
			cells := make([][]string, len(rows))
			for i, r := range rows {
				cells[i] = p.cells(r)
			}
			if p.shown == nil || !slices.EqualFunc(cells, p.shown, func(a, b []string) bool { return slices.Equal(a, b) }) {
				p.shown = cells
			}
			p.rows = rows
			return p.shown
		},
		Group: func(i int) string { return p.rows[i].group },
		Words: func(i int) string { return p.rows[i].about + " " + strings.Join(p.rows[i].detail, " ") },
		Detail: func(i int) []string {
			switch r := p.rows[i]; {
			case r.setting != nil:
				return p.options.Detail(r.setting)
			case r.advanced:
				return nil
			}
			return p.rows[i].detail
		},
		Facts: func(i int) []render.Fact {
			if facts := p.rows[i].facts; facts != nil {
				return facts
			}
			return p.options.Facts(p.rows[i].setting)
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "") },
		Free:  map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			switch r := p.rows[i]; {
			case r.setting != nil:
				return p.options.Hints(r.setting)
			case r.advanced:
				return []wm.Hint{{Action: "hub.use", Label: "open"}}
			case r.run != nil:
				return []wm.Hint{{Action: "hub.use", Label: r.verb}}
			}
			return []wm.Hint{}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				switch r := p.rows[i]; {
				case r.setting != nil:
					return p.options.Change(r.setting)
				case r.advanced:
					_, open, _ := p.options.OwnAdvanced(llamacppconfig.Key)
					return open()
				case r.run != nil:
					return r.run(l)
				}
				return nil
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if setting := p.rows[i].setting; setting != nil {
					return p.options.Reset(l, setting)
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return p.load(true) },
		},
	})
	p.list.ToggleDetail()
	var cmd tea.Cmd
	if hub == nil {
		hub, cmd = p.kit.Show(Screen, p.list)
	} else {
		cmd = hub.Push(p.list)
	}
	p.hub = hub
	p.options = configapp.NewRows(p.kit, p.hub, p.settings, p.profile)
	p.options.Watch(p.list)
	return tea.Batch(cmd, p.options.Load(nil), p.load(true), p.watch())
}

// load reads the local models' status and the catalog, with a spinner in the hub's foot while the user waits on them and no other work
// shows a spinner. A failed read raises its reason as a toast when the user waits on it and on the first failure after a good read, so
// the watch's reads do not repeat it.
func (p *page) load(busy bool) tea.Cmd {
	busy = busy && !p.hub.Waiting()
	if busy {
		p.hub.Busy("Reading the local models...")
	}
	ctx := p.kit.Env.Ctx
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		overview, err := p.service.Overview(ctx, &llamacppv1.OverviewRequest{Profile: p.profile})
		var fits []*llamacppv1.Fit
		if err == nil {
			var catalog *llamacppv1.CatalogResponse
			if catalog, err = p.service.Catalog(ctx, &llamacppv1.CatalogRequest{Profile: p.profile}); err == nil {
				fits = catalog.GetFits()
			}
		}
		return func() tea.Cmd {
			if busy {
				p.hub.Quiet()
			}
			told := err != nil && (busy || p.err == nil)
			p.loaded, p.err = true, err
			if err == nil {
				p.overview, p.fits = overview, fits
			}
			p.list.Refresh()
			if told {
				return p.hub.Fail(lang.Reason(err))
			}
			return nil
		}
	})
}

// Reads the page again every little while it shows, often while something moves. The page shown again starts it once more
func (p *page) watch() tea.Cmd {
	if p.watching {
		return nil
	}
	p.watching = true
	return p.tick()
}

func (p *page) tick() tea.Cmd {
	every := idleEvery
	if p.moving() {
		every = busyEvery
	}
	return tui.After(p.kit.Env.Ctx, every, func() tea.Cmd {
		switch {
		case !p.hub.Shown():
			p.watching = false
			return nil
		case p.hub.Waiting(), p.hub.Top() != wm.Card(p.list):
			return p.tick()
		}
		return tea.Batch(p.tick(), p.load(false))
	})
}

// Whether a job runs or a model loads, which the page follows closely
func (p *page) moving() bool {
	o := p.overview
	if o == nil {
		return false
	}
	return slices.ContainsFunc(o.GetJobs(), func(j *llamacppv1.Job) bool { return j.GetState() == "running" }) ||
		slices.ContainsFunc(o.GetLoaded(), func(l *llamacppv1.Loaded) bool { return l.GetStatus() == "loading" })
}

func (p *page) cells(r row) []string {
	switch {
	case r.setting != nil:
		return p.options.Cells(r.setting)
	case r.advanced:
		cells, _, _ := p.options.OwnAdvanced(llamacppconfig.Key)
		return cells
	}
	return []string{r.title, r.value, r.about}
}

// Rows: the computer, the engine and the server, the models in memory, the jobs, the models on disk, the catalog, the ways to find more,
// and the options
func (p *page) order() []row {
	if !p.loaded || p.err != nil || p.overview == nil {
		return nil
	}
	o := p.overview
	rows := p.computer(o)
	rows = append(rows, p.engine(o)...)
	for _, l := range o.GetLoaded() {
		rows = append(rows, p.inMemory(l))
	}
	for _, j := range slices.Backward(o.GetJobs()) {
		if j.GetState() == "running" || j.GetState() == "paused" || time.Since(time.Unix(j.GetEndedUnix(), 0)) < endedShown {
			rows = append(rows, p.job(j))
		}
	}
	for _, m := range o.GetModels() {
		rows = append(rows, p.model(o, m))
	}
	for _, f := range p.fits {
		rows = append(rows, p.fit(f))
	}
	rows = append(rows, p.more()...)
	everyday, rare := p.options.Own(llamacppconfig.Key)
	_, _, apart := p.options.OwnAdvanced(llamacppconfig.Key)
	if !apart {
		everyday = append(everyday, rare...)
	}
	for _, setting := range everyday {
		rows = append(rows, row{group: optionsGroup, setting: setting})
	}
	if apart {
		rows = append(rows, row{group: optionsGroup, advanced: true})
	}
	return rows
}

// computer returns the computer rows: graphics, memory, battery and processor, and what each lets the models do
func (p *page) computer(o *llamacppv1.OverviewResponse) []row {
	graphics := row{group: computerGroup, title: "Graphics", about: "No graphics icebath can use, so the models run on the processor"}
	if gpus := o.GetGpus(); len(gpus) > 0 {
		graphics.value, graphics.about = gpus[0].GetName(), gpuWords(gpus[0])
		for _, g := range gpus {
			name := strings.TrimSpace(g.GetName())
			if name == "" {
				if g.GetCuda() != "" {
					name = "CUDA device"
				} else {
					name = "Graphics device"
				}
			}
			graphics.facts = append(graphics.facts, render.Fact{Label: name, Value: strs.Full(gpuWords(g))})
		}
	}
	plan := fmt.Sprintf("The models can use %s on the graphics card and %s more in the computer's memory.",
		strs.Bytes(o.GetBudgetGpu()), strs.Bytes(o.GetBudgetRam()))
	if o.GetUnified() {
		plan = fmt.Sprintf("The graphics card shares the computer's memory, and the models can use %s of it.", strs.Bytes(o.GetBudgetGpu()))
	}
	graphics.detail = append(graphics.detail, plan)
	memory := row{group: computerGroup, title: "Memory", value: strs.Bytes(o.GetMemoryTotal()),
		about: strs.Bytes(o.GetMemoryAvailable()) + " free now", detail: []string{plan}}
	rows := []row{graphics, memory}
	if b := o.GetBattery(); b.GetPresent() {
		battery := row{group: computerGroup, title: "Battery", value: fmt.Sprintf("%d%%", b.GetPercent()), about: "Plugged in"}
		if b.GetDraining() {
			battery.about = "Runs on battery"
		}
		battery.detail = []string{"On battery in the options says what the models do while the computer runs on battery: run as on power, " +
			"save power with smaller windows and quicker unloading, or pause until it is plugged in."}
		rows = append(rows, battery)
	}
	if cpu := o.GetCpu(); len(cpu) > 0 {
		rows = append(rows, row{group: computerGroup, title: "Processor", value: fmt.Sprintf("%d features", len(cpu)),
			about: strings.Join(cpu, ", "), detail: []string{"Instruction sets the engine on the processor uses: " + strs.And(cpu) + "."}})
	}
	return rows
}

// gpuWords describes a graphics device in words
func gpuWords(g *llamacppv1.Gpu) string {
	var parts []string
	switch {
	case g.GetShared():
		parts = append(parts, "Shares system memory")
	case g.GetMemory() > 0:
		part := strs.Bytes(g.GetMemory())
		if g.GetFree() > 0 {
			part += ", " + strs.Bytes(g.GetFree()) + " free"
		}
		parts = append(parts, part)
	}
	if g.GetCuda() != "" {
		parts = append(parts, "CUDA "+g.GetCuda())
	} else if g.GetDriver() != "" {
		parts = append(parts, "driver "+g.GetDriver())
	}
	if g.GetBusy() > 0 {
		parts = append(parts, fmt.Sprintf("%d%% busy", g.GetBusy()))
	}
	return strs.Full(strings.Join(parts, ", "))
}

// engine returns the rows for the engine, the server and the models folder
func (p *page) engine(o *llamacppv1.OverviewResponse) []row {
	t := p.kit.Env.Theme
	var engine row
	if o.GetEngine() == "" {
		engine = row{group: engineGroup, title: "Engine", about: "Install llama.cpp runtime",
			verb: "install", run: func(*cards.List) tea.Cmd { return p.install() }}
	} else {
		title := o.GetEngine()
		for _, rung := range o.GetLadder() {
			if rung.GetBackend() == o.GetEngine() {
				title = rung.GetTitle()
			}
		}
		engine = row{group: engineGroup, title: "Engine", value: title, about: title + " runtime", verb: "open",
			run: func(*cards.List) tea.Cmd { return p.engines() }}
	}
	for _, rung := range o.GetLadder() {
		engine.facts = append(engine.facts, rungFact(rung, t))
	}
	server := p.serverRow(o)
	folder := row{group: engineGroup, title: "Folder", value: strs.Bytes(o.GetFolderSize()),
		about: fmt.Sprintf("%s, %s free", o.GetFolder(), strs.Bytes(o.GetFree())),
		verb:  "change"}
	folder.run = func(*cards.List) tea.Cmd {
		everyday, rare := p.options.Own(llamacppconfig.Key)
		for _, setting := range slices.Concat(everyday, rare) {
			if setting.GetKey() == llamacppconfig.ModelsDir {
				return p.options.Change(setting)
			}
		}
		return p.hub.Fail("Local models is still reading its options. Try again in a moment.")
	}
	return []row{engine, server, folder}
}

// rungFact returns an engine ladder rung as a kit fact: its name as the label, and whether it is installed with its rank reason as the
// value, in red when it failed to start and dim when it is out.
func rungFact(rung *llamacppv1.Rung, t theme.Theme) render.Fact {
	said := strs.Full(rung.GetWhy())
	if rung.GetInstalled() != "" {
		said = "Installed, " + rung.GetInstalled() + ". " + said
	}
	switch {
	case rung.GetFailed() != "":
		said = render.Bad(said+" It did not start: "+strs.Full(rung.GetFailed()), t)
	case rung.GetOut():
		said = render.Dim(said, t)
	}
	return render.Fact{Label: rung.GetTitle(), Value: said}
}

// serverRow returns the server row: running or stopped, and the action that starts or stops the server
func (p *page) serverRow(o *llamacppv1.OverviewResponse) row {
	t := p.kit.Env.Theme
	s := o.GetServer()
	r := row{group: engineGroup, title: "Server"}
	if s.GetRunning() {
		r.value = render.Good("Running", t)
		r.about = fmt.Sprintf("On port %d since %s, with the %s engine", s.GetPort(), time.Unix(s.GetSinceUnix(), 0).Format(time.Kitchen),
			s.GetBackend())
		r.verb = "stop"
		r.run = func(l *cards.List) tea.Cmd {
			l.Confirm(cards.Question{Text: "Stop the local model server? Every model in memory is unloaded.", Verb: "Stop"}, func() tea.Cmd {
				return p.act("Stopping the server...", func(ctx context.Context) (*llamacppv1.ActionResponse, error) {
					return p.service.Stop(ctx, &llamacppv1.StopRequest{Profile: p.profile})
				})
			})
			return nil
		}
		var blocks [][]string
		blocks = append(blocks, []string{fmt.Sprintf("Listening at %s (max %d loaded models, shared locally).", s.GetAddress(), s.GetMost())})
		if n := s.GetRestarts(); n > 0 {
			blocks = append(blocks, []string{render.Warm(fmt.Sprintf("Restarted %s in the last 24h.", strs.Counted(float64(n), "time")), t)})
		}
		blocks = append(blocks, []string{render.Dim("Log: "+s.GetLog(), t)})
		if o.GetUnready() != "" {
			blocks = append(blocks, []string{render.Bad(o.GetUnready(), t)})
		}
		r.detail = render.Blocks(blocks...)
	} else {
		r.value = render.Dim("Stopped", t)
		r.about = "Start it to load models"
		if o.GetEnabled() {
			r.about = "Starts on demand for llama.cpp sessions"
		}
		r.verb = "start"
		r.run = func(*cards.List) tea.Cmd {
			return follow(p, "Starting the server", p.service.Start, &llamacppv1.StartRequest{Profile: p.profile})
		}
		var blocks [][]string
		if n := s.GetRestarts(); n > 0 {
			blocks = append(blocks, []string{render.Warm(fmt.Sprintf("Restarted %s in the last 24h.", strs.Counted(float64(n), "time")), t)})
		}
		blocks = append(blocks, []string{render.Dim("Log: "+s.GetLog(), t)})
		if o.GetUnready() != "" {
			blocks = append(blocks, []string{render.Bad(o.GetUnready(), t)})
		}
		r.detail = render.Blocks(blocks...)
	}
	return r
}

// inMemory returns the row for a model in memory: its memory use and context window, and the action that unloads it
func (p *page) inMemory(l *llamacppv1.Loaded) row {
	t := p.kit.Env.Theme
	r := row{group: memoryGroup, title: l.GetId(), value: strs.Bytes(l.GetMemory()), verb: "unload"}
	window := max(l.GetGranted(), l.GetWindow())
	switch {
	case l.GetStatus() == "loading" && l.GetPercent() > 0:
		r.value, r.about = render.Warm(fmt.Sprintf("%d%%", l.GetPercent()), t), "Loading into memory"
	case l.GetStatus() == "loading":
		r.value, r.about = render.Warm("Loading", t), "Loading into memory"
	case l.GetSpilled():
		r.about = fmt.Sprintf("A window of %dK, part of it in the computer's memory, slower", window/1024)
	default:
		r.about = fmt.Sprintf("A window of %dK, all on the graphics", window/1024)
	}
	var blocks [][]string
	if l.GetReason() != "" {
		blocks = append(blocks, []string{"Window: " + strs.Full(l.GetReason())})
	}
	if l.GetOf() > 0 && l.GetLayers() < l.GetOf() {
		blocks = append(blocks, []string{fmt.Sprintf("%d/%d layers run on the GPU and the rest on the CPU.", l.GetLayers(), l.GetOf())})
	}
	if used := l.GetUsedUnix(); used > 0 {
		blocks = append(blocks, []string{render.Dim("Last used at "+time.Unix(used, 0).Format(time.Kitchen)+".", t)})
	}
	r.detail = render.Blocks(blocks...)
	id := l.GetId()
	r.run = func(cl *cards.List) tea.Cmd {
		cl.Confirm(cards.Question{Text: "Unload " + id + "? Its memory is freed, and the next session that asks loads it again.", Verb: "Unload"},
			func() tea.Cmd {
				return p.act("Unloading "+id+"...", func(ctx context.Context) (*llamacppv1.ActionResponse, error) {
					return p.service.Unload(ctx, &llamacppv1.ModelRequest{Profile: p.profile, Model: id})
				})
			})
		return nil
	}
	return r
}

// job returns the row for a job: its progress, and the action that pauses or resumes it
func (p *page) job(j *llamacppv1.Job) row {
	t := p.kit.Env.Theme
	r := row{group: jobsGroup, title: j.GetTitle(), about: strs.Filled(j.GetPhase(), j.GetState())}
	switch j.GetState() {
	case "running":
		r.value = render.Warm("Running", t)
		if j.GetTotal() > 0 {
			r.value = render.Warm(fmt.Sprintf("%d%%", j.GetDone()*100/j.GetTotal()), t)
		}
	case "paused":
		r.value = render.Dim("Paused", t)
	case "failed":
		r.value = render.Bad("Failed", t)
	default:
		r.value = render.Good("Done", t)
	}
	r.detail = []string{strs.Full(r.about)}
	if line := progress(j); line != "" {
		r.detail = append(r.detail, line)
	}
	if j.GetDetail() != "" {
		r.detail = append(r.detail, strs.Full(j.GetDetail()))
	}
	if j.GetError() != "" {
		r.detail = append(r.detail, render.Bad(strs.Full(j.GetError()), t))
	}
	id, model := j.GetId(), j.GetModel()
	switch {
	case j.GetPausable():
		r.verb, r.run = "pause", func(*cards.List) tea.Cmd {
			return p.act("Pausing...", func(ctx context.Context) (*llamacppv1.ActionResponse, error) {
				return p.service.Pause(ctx, &llamacppv1.JobRequest{Profile: p.profile, Id: id})
			})
		}
	case (j.GetState() == "paused" || j.GetState() == "failed") && model != "" && j.GetKind() == "download":
		r.verb, r.run = "resume", func(*cards.List) tea.Cmd {
			return follow(p, "Downloading "+j.GetTitle(), p.service.Download, &llamacppv1.DownloadRequest{Profile: p.profile, Entry: model})
		}
	case (j.GetState() == "paused" || j.GetState() == "failed") && model != "" && j.GetKind() == "use":
		r.verb, r.run = "resume", func(*cards.List) tea.Cmd {
			return follow(p, "Getting "+j.GetTitle()+" ready", p.service.Use, &llamacppv1.ModelRequest{Profile: p.profile, Model: model})
		}
	case (j.GetState() == "paused" || j.GetState() == "failed") && j.GetKind() == "install":
		r.verb, r.run = "resume", func(*cards.List) tea.Cmd { return p.install() }
	}
	return r
}

// progress returns a job's progress in bytes, its speed and its time left, or an empty string when the job does not transfer any bytes.
func progress(j *llamacppv1.Job) string {
	if j.GetTotal() <= 0 || j.GetKind() == "load" {
		return ""
	}
	line := fmt.Sprintf("%s of %s", strs.Bytes(j.GetDone()), strs.Bytes(j.GetTotal()))
	if j.GetRate() > 0 {
		line += fmt.Sprintf(", %s a second", strs.Bytes(int64(j.GetRate())))
	}
	if left := j.GetLeftSeconds(); left > 0 {
		line += ", " + strs.Elapsed(time.Duration(left)*time.Second) + " left"
	}
	return line + "."
}

// model returns the row for a model on disk: its size and the context window it gets here, or the reason it cannot load, and the actions
// for the model
func (p *page) model(o *llamacppv1.OverviewResponse, m *llamacppv1.Model) row {
	t := p.kit.Env.Theme
	id := m.GetId()
	primary := id == o.GetPrimary()
	title := id
	if mark := p.kit.Mark(o.GetPrimary() != "", primary); mark != "" {
		title = mark + " " + id
	}
	r := row{group: modelsGroup, title: title, value: strs.Bytes(m.GetSize()), verb: "choose"}
	var abilities []string
	if m.GetTools() {
		abilities = append(abilities, "uses tools")
	}
	if m.GetThinks() {
		abilities = append(abilities, "thinks")
	}
	if m.GetSees() {
		abilities = append(abilities, "sees pictures")
	}
	switch {
	case m.GetProblem() != "":
		r.about = render.Bad("Can't be loaded", t)
		r.detail = []string{render.Bad(strs.Full(m.GetProblem()), t)}
	case m.GetReach() > 0:
		r.about = fmt.Sprintf("Up to a window of %dK here", m.GetReach()/1024)
	default:
		r.about = render.Bad("Too large for this computer", t)
	}
	if len(abilities) > 0 && m.GetProblem() == "" {
		r.about += ", " + strs.And(abilities)
	}
	facts := []string{}
	if m.GetName() != "" && m.GetName() != id {
		facts = append(facts, m.GetName())
	}
	if m.GetArchitecture() != "" {
		facts = append(facts, "the "+m.GetArchitecture()+" architecture")
	}
	if m.GetQuant() != "" {
		facts = append(facts, "quantized "+m.GetQuant())
	}
	if m.GetTrained() > 0 {
		facts = append(facts, fmt.Sprintf("trained for %dK tokens", m.GetTrained()/1024))
	}
	if len(facts) > 0 {
		r.detail = append(r.detail, strs.Sentence(strings.Join(facts, ", "))+".")
	}
	if primary {
		r.detail = append(r.detail, "New sessions use it.")
	}
	r.detail = append(r.detail, render.Dim(m.GetPath(), t))
	r.run = func(*cards.List) tea.Cmd { return p.modelActions(o, m) }
	return r
}

// What can be done with a model on disk, picked from a list
func (p *page) modelActions(o *llamacppv1.OverviewResponse, m *llamacppv1.Model) tea.Cmd {
	id := m.GetId()
	request := &llamacppv1.ModelRequest{Profile: p.profile, Model: id}
	inMemory := slices.ContainsFunc(o.GetLoaded(), func(l *llamacppv1.Loaded) bool { return l.GetId() == id })
	choices := []tui.Choice{
		{ID: "use", Title: "Use", Detail: "Make it the model of new sessions and load it now"},
		{ID: "choose", Title: "Choose", Detail: "Make it the model of new sessions, loaded when a session asks"},
	}
	if inMemory {
		choices = append(choices, tui.Choice{ID: "unload", Title: "Unload", Detail: "Free the memory it uses"})
	} else {
		choices = append(choices, tui.Choice{ID: "load", Title: "Load", Detail: "Load it into memory now, so it answers at once"})
	}
	choices = append(choices, tui.Choice{ID: "check", Title: "Check", Detail: "Make sure its files are the ones that were downloaded"},
		tui.Choice{ID: "delete", Title: "Delete", Detail: "Delete it from this computer, freeing " + strs.Bytes(m.GetSize())})
	if m.GetProblem() != "" {
		choices = slices.DeleteFunc(choices, func(c tui.Choice) bool { return c.ID != "check" && c.ID != "delete" })
	}
	return p.kit.Pick(p.hub, id, "Go", choices, "", func(choice tui.Choice) tea.Cmd {
		switch choice.ID {
		case "use":
			return follow(p, "Getting "+id+" ready", p.service.Use, request)
		case "choose":
			return p.act("Choosing "+id+"...", func(ctx context.Context) (*llamacppv1.ActionResponse, error) {
				return p.service.Choose(ctx, request)
			})
		case "unload":
			return p.act("Unloading "+id+"...", func(ctx context.Context) (*llamacppv1.ActionResponse, error) {
				return p.service.Unload(ctx, request)
			})
		case "load":
			return follow(p, "Loading "+id, p.service.Load, request)
		case "check":
			return follow(p, "Checking "+id, p.service.Check, request)
		}
		p.list.Confirm(cards.Question{Text: fmt.Sprintf("Delete %s from this computer? It frees %s, and downloading it again takes a while.",
			id, strs.Bytes(m.GetSize())), Verb: "Delete", Deletes: true}, func() tea.Cmd {
			return p.act("Deleting "+id+"...", func(ctx context.Context) (*llamacppv1.ActionResponse, error) {
				return p.service.Delete(ctx, request)
			})
		})
		return nil
	})
}

// fit returns the row for a catalog model from Hugging Face: what it downloads, whether it fits this computer and why, and the action
// that gets it.
func (p *page) fit(f *llamacppv1.Fit) row {
	t := p.kit.Env.Theme
	title := f.GetName()
	if f.GetRecommended() {
		title = render.Good(title, t)
	}
	r := row{group: catalogGroup, title: title, value: strs.Bytes(f.GetSize()), about: strs.Sentence(f.GetWhy())}
	switch {
	case f.GetDownloaded() != "":
		r.value = render.Good("On disk", t)
	case !f.GetFits():
		r.value = render.Dim(strs.Bytes(f.GetSize()), t)
	}
	r.detail = []string{strs.Full(f.GetDescription())}
	facts := []string{f.GetQuant() + " build"}
	if f.GetSees() {
		facts = append(facts, "sees pictures")
	}
	if f.GetSpeed() > 0 {
		facts = append(facts, fmt.Sprintf("about %.0f tokens a second here", f.GetSpeed()))
	}
	r.detail = append(r.detail, strs.Sentence(strings.Join(facts, ", "))+".", strs.Full(f.GetWhy()))
	if f.GetRecommended() {
		r.detail = append(r.detail, render.Good("The pick for this computer: "+strs.Lower(strs.Full(f.GetReason())), t))
	}
	if f.GetNeeds() != "" {
		r.detail = append(r.detail, render.Warm(fmt.Sprintf("It needs llama.cpp %s or newer. Update the engine in Programs first.", f.GetNeeds()), t))
	}
	r.detail = append(r.detail, render.Dim("From huggingface.co/"+f.GetRepo(), t))
	r.verb = "get"
	r.run = func(*cards.List) tea.Cmd { return p.fitActions(f) }
	return r
}

// fitActions gets a catalog model: using it, downloaded first where it is missing, or downloading the build that fits alone. Its licence
// is shown first.
func (p *page) fitActions(f *llamacppv1.Fit) tea.Cmd {
	if !f.GetFits() && f.GetDownloaded() == "" {
		return p.hub.Fail(strs.Full(f.GetWhy()))
	}
	id := f.GetId()
	if f.GetDownloaded() != "" {
		id = f.GetDownloaded()
	}
	ctx := p.kit.Env.Ctx
	p.hub.Busy("Reading the " + f.GetName() + " licence...")
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		license := ""
		if read, err := p.service.License(ctx, &llamacppv1.LicenseRequest{Profile: p.profile, Repo: f.GetRepo()}); err == nil {
			license = read.GetLicense()
		}
		return func() tea.Cmd {
			p.hub.Quiet()
			intro := []string{strs.Full(f.GetDescription())}
			if license != "" {
				intro = append(intro, "Its licence is "+license+". Read it on huggingface.co/"+f.GetRepo()+" before you use the model.")
			} else {
				intro = append(intro, "Read its licence on huggingface.co/"+f.GetRepo()+" before you use the model.")
			}
			if f.GetDownloaded() == "" {
				intro = append(intro, fmt.Sprintf("It downloads %s.", strs.Bytes(f.GetSize())))
			}
			choices := []tui.Choice{{ID: "use", Title: "Use", Detail: "Make it the model of new sessions and load it, downloaded first where it is missing"}}
			if f.GetDownloaded() == "" {
				choices = append(choices, tui.Choice{ID: "download", Title: "Download", Detail: "Download it alone, to use later"})
			}
			return p.kit.PickFrom(p.hub, f.GetName(), intro, "Go", choices, "", func(choice tui.Choice) tea.Cmd {
				if choice.ID == "download" {
					return follow(p, "Downloading "+f.GetName(), p.service.Download, &llamacppv1.DownloadRequest{Profile: p.profile,
						Repo: f.GetRepo()})
				}
				return follow(p, "Getting "+f.GetName()+" ready", p.service.Use, &llamacppv1.ModelRequest{Profile: p.profile, Model: id})
			})
		}
	})
}

// more returns the rows that find more: a Hugging Face search, the other servers on this computer, the engines, and a fresh catalog
// read.
func (p *page) more() []row {
	return []row{
		{group: moreGroup, title: "Search", about: "Find models on Hugging Face and download one", verb: "search",
			detail: []string{"Searches Hugging Face for models in the GGUF format llama.cpp runs, and shows how each build fits this computer."},
			run:    func(*cards.List) tea.Cmd { return p.search() }},
		{group: moreGroup, title: "Other llama.cpp servers", about: "llama-server instances running on this computer", verb: "find",
			detail: []string{"Looks for llama.cpp servers on this computer and adds one as a provider."},
			run:    func(*cards.List) tea.Cmd { return p.servers() }},
		{group: moreGroup, title: "Engines", about: "The builds of llama.cpp for this computer, best first", verb: "open",
			detail: []string{"Each engine is a program in Programs, where it is installed, updated, pinned and removed."},
			run:    func(*cards.List) tea.Cmd { return p.engines() }},
		{group: moreGroup, title: "Catalog", about: "Read the most downloaded models from Hugging Face again", verb: "read",
			detail: []string{"The catalog refreshes automatically every few hours."},
			run: func(*cards.List) tea.Cmd {
				return p.act("Reading Hugging Face...", func(ctx context.Context) (*llamacppv1.ActionResponse, error) {
					return p.service.Refresh(ctx, &llamacppv1.RefreshRequest{Profile: p.profile})
				})
			}},
	}
}

// Searches Hugging Face for the words asked, then picks a repository, then one of its builds, then downloads it
func (p *page) search() tea.Cmd {
	field := cards.Field{Label: "Model name"}
	return p.kit.Ask(p.hub, "Search Hugging Face", field, "Search", func(words string) tea.Cmd {
		ctx := p.kit.Env.Ctx
		p.hub.Busy("Searching Hugging Face...")
		return tui.AsyncTo(p.hub, func() func() tea.Cmd {
			found, err := p.service.Search(ctx, &llamacppv1.SearchRequest{Profile: p.profile, Words: words})
			return func() tea.Cmd {
				p.hub.Quiet()
				switch {
				case err != nil:
					return p.hub.Fail(lang.Reason(err))
				case len(found.GetRepos()) == 0:
					return p.hub.Fail("Hugging Face has no GGUF model that matches " + words + ".")
				}
				var choices []tui.Choice
				for _, repo := range found.GetRepos() {
					detail := fmt.Sprintf("%s downloads, %s likes", strs.Thousands(repo.GetDownloads()), strs.Thousands(repo.GetLikes()))
					if repo.GetGated() {
						detail += ", asks you to accept its terms first"
					}
					choices = append(choices, tui.Choice{ID: repo.GetId(), Title: repo.GetId(), Detail: detail})
				}
				return p.kit.Pick(p.hub, "Models on Hugging Face", "Open", choices, "", func(choice tui.Choice) tea.Cmd {
					return p.builds(choice.ID)
				})
			}
		})
	})
}

// builds lists the builds in a Hugging Face repository and how each build fits, then downloads the build that the user picks
func (p *page) builds(repo string) tea.Cmd {
	ctx := p.kit.Env.Ctx
	p.hub.Busy("Reading " + repo + "...")
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		files, err := p.service.Files(ctx, &llamacppv1.FilesRequest{Profile: p.profile, Repo: repo})
		return func() tea.Cmd {
			p.hub.Quiet()
			switch {
			case err != nil:
				return p.hub.Fail(lang.Reason(err))
			case len(files.GetBuilds()) == 0:
				return p.hub.Fail(repo + " has no model file llama.cpp runs.")
			}
			intro := []string{"Pick a build: a larger one is better and slower."}
			if license := files.GetLicense(); license != "" {
				intro = append(intro, "Its licence is "+license+". Read it on huggingface.co/"+repo+" before you use the model.")
			} else {
				intro = append(intro, "It doesn't state a licence. Read its page on huggingface.co/"+repo+" before you use the model.")
			}
			var choices []tui.Choice
			paths := map[string][]string{}
			for _, b := range files.GetBuilds() {
				id := strings.Join(b.GetPaths(), "\n")
				paths[id] = b.GetPaths()
				group := "Fits"
				if !b.GetFits() {
					group = "Too large"
				}
				choices = append(choices, tui.Choice{ID: id, Title: b.GetQuant(), Group: group,
					Detail: strs.Bytes(b.GetSize()) + ", " + strs.Lower(b.GetFit())})
			}
			return p.kit.PickFrom(p.hub, repo, intro, "Download", choices, "", func(choice tui.Choice) tea.Cmd {
				return follow(p, "Downloading "+repo, p.service.Download, &llamacppv1.DownloadRequest{Profile: p.profile, Repo: repo,
					Paths: paths[choice.ID]})
			})
		}
	})
}

// servers lists the other model servers on this computer and adds the server that the user picks to the profile as a provider
func (p *page) servers() tea.Cmd {
	ctx := p.kit.Env.Ctx
	p.hub.Busy("Looking for model servers...")
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		found, err := p.service.Servers(ctx, &llamacppv1.ServersRequest{Profile: p.profile})
		return func() tea.Cmd {
			p.hub.Quiet()
			switch {
			case err != nil:
				return p.hub.Fail(lang.Reason(err))
			case len(found.GetServers()) == 0:
				return p.hub.Fail("No other llama.cpp server answers on this computer. Start llama-server, then look again.")
			}
			var choices []tui.Choice
			for _, s := range found.GetServers() {
				detail := serves(s)
				choice := tui.Choice{ID: fmt.Sprint(s.GetPort()), Title: s.GetKind() + " " + where(s), Detail: detail, Group: "New", Verb: "Add"}
				if s.GetProvider() != "" {
					choice.Group, choice.Verb = "In the profile", "Close"
				}
				choices = append(choices, choice)
			}
			return p.kit.Pick(p.hub, "Other servers", "Add", choices, "", func(choice tui.Choice) tea.Cmd {
				for _, s := range found.GetServers() {
					if fmt.Sprint(s.GetPort()) != choice.ID {
						continue
					}
					if s.GetProvider() != "" {
						return p.hub.Done(fmt.Sprintf("%s is already the profile's provider %s.", s.GetKind(), s.GetProvider()))
					}
					port := s.GetPort()
					return p.act("Adding "+s.GetKind()+"...", func(ctx context.Context) (*llamacppv1.ActionResponse, error) {
						return p.service.AddServer(ctx, &llamacppv1.AddServerRequest{Profile: p.profile, Port: port})
					})
				}
				return nil
			})
		}
	})
}

// where describes where another server listens, in words for the user
func where(s *llamacppv1.Other) string {
	if parsed, err := url.Parse(s.GetAddress()); err == nil && parsed.Hostname() != "127.0.0.1" {
		return "at " + parsed.Host
	}
	return fmt.Sprintf("on port %d", s.GetPort())
}

// What another server serves, in words
func serves(s *llamacppv1.Other) string {
	switch {
	case s.GetKeyed():
		return "It asks for a key, so its models are not listed"
	case len(s.GetModels()) == 0:
		return "It isn't serving a model yet"
	}
	line := strs.And(s.GetModels())
	if n := len(s.GetLoaded()); n > 0 {
		line += fmt.Sprintf(", %d in memory", n)
	}
	return line
}

// The ladder of engines for this computer, one picked: its page in Programs, or tried again where it did not start
func (p *page) engines() tea.Cmd {
	o := p.overview
	if o == nil {
		return p.hub.Fail("The local models are still being read. Try again in a moment.")
	}
	t := p.kit.Env.Theme
	var choices []tui.Choice
	for _, rung := range o.GetLadder() {
		group := "For this computer"
		if rung.GetOut() {
			group = "Out"
		}
		detail := strs.Sentence(rung.GetWhy())
		verb := "Open"
		switch {
		case rung.GetFailed() != "":
			detail, verb = render.Bad("It did not start: "+strs.Lower(rung.GetFailed()), t), "Retry"
		case rung.GetInstalled() != "":
			detail = "Installed, " + rung.GetInstalled() + ". " + detail
		}
		choices = append(choices, tui.Choice{ID: rung.GetBackend(), Title: rung.GetTitle(), Detail: detail, Group: group, Verb: verb})
	}
	return p.kit.PickFrom(p.hub, "Engines", []string{"Builds of llama.cpp for this computer, best first. Automatic starts the first one " +
		"installed that runs, and the next one down where it does not start."}, "Open", choices, o.GetEngine(), func(choice tui.Choice) tea.Cmd {
		for _, rung := range o.GetLadder() {
			if rung.GetBackend() != choice.ID {
				continue
			}
			if rung.GetFailed() != "" {
				backend := rung.GetBackend()
				return p.act("Letting "+rung.GetTitle()+" be tried again...", func(ctx context.Context) (*llamacppv1.ActionResponse, error) {
					return p.service.Retry(ctx, &llamacppv1.RetryRequest{Profile: p.profile, Backend: backend})
				})
			}
			return p.kit.Open(packagesapp.Screen, profile.Join(p.profile, packageOf(rung.GetBackend())))
		}
		return nil
	})
}

// act runs a service action with a spinner, shows what it did or why it failed, then reads the page again
func (p *page) act(busy string, call func(ctx context.Context) (*llamacppv1.ActionResponse, error)) tea.Cmd {
	p.hub.Busy(busy)
	ctx := p.kit.Env.Ctx
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		got, err := call(ctx)
		return func() tea.Cmd {
			if err != nil {
				return tea.Batch(p.hub.Fail(lang.Reason(err)), p.load(false))
			}
			return tea.Batch(p.hub.Done(got.GetSaid()), p.load(false))
		}
	})
}

// follow starts a service job and follows it on its own page until it ends: each step as a line, the progress under the steps, and how
// the job ended. The job keeps running in the server when the user closes the page, and the Local models page shows it
func follow[R any](p *page, title string, start func(context.Context, *R) (*llamacppv1.JobResponse, error), request *R) tea.Cmd {
	return p.kit.Job(p.hub, title, func(out tui.Output) tui.Outcome {
		ctx := p.kit.Env.Ctx
		started, err := start(ctx, request)
		if err != nil {
			return tui.Outcome{Err: err}
		}
		id, phase := started.GetJob().GetId(), ""
		for {
			listed, err := p.service.Jobs(ctx, &llamacppv1.JobsRequest{Profile: p.profile})
			if err != nil {
				return tui.Outcome{Err: err}
			}
			i := slices.IndexFunc(listed.GetJobs(), func(j *llamacppv1.Job) bool { return j.GetId() == id })
			if i < 0 {
				return tui.Outcome{Err: errors.New("The server restarted and lost the job. Check its status in Local models.")}
			}
			j := listed.GetJobs()[i]
			if j.GetPhase() != phase {
				phase = j.GetPhase()
				out.Line(strs.Full(phase), tui.ToneStep)
			}
			status := strs.Filled(j.GetDetail(), phase)
			if line := progress(j); line != "" {
				status = line
			}
			out.Status(status)
			switch j.GetState() {
			case "done":
				return tui.Outcome{Note: strs.Full(strs.Filled(j.GetDetail(), j.GetPhase()))}
			case "failed":
				out.Line(strs.Full(j.GetError()), tui.ToneBad)
				return tui.Outcome{Problems: true, Note: strs.Full(j.GetError())}
			case "paused":
				return tui.Outcome{Note: strs.Full(j.GetDetail()), Info: true}
			}
			select {
			case <-ctx.Done():
				return tui.Outcome{Err: ctx.Err()}
			case <-time.After(500 * time.Millisecond):
			}
		}
	}, func() tea.Cmd { return p.load(false) })
}

// Installs the engine this computer runs, down its ladder, on a page that follows it
func (p *page) install() tea.Cmd {
	return follow(p, "Installing the engine", p.service.Install, &llamacppv1.InstallRequest{Profile: p.profile})
}

// packageOf returns the Programs entry for the engine package, or the engine name when no package is known
func packageOf(backend string) string {
	if b, ok := llamacpppackages.Named(backend); ok {
		return b.Package
	}
	return backend
}
