package app

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Creation methods and starting-point options for the add-profile flow.
const (
	wayMake    = "make"
	wayImport  = "import"
	wayInstall = "install"

	startNothing  = "nothing"
	startSettings = "settings"
	startBare     = "bare"
	startAll      = "all"
)

// adding stores answers collected across the multi-step add-profile flow.
type adding struct {
	way, name, start, from string
	channels               bool
}

// add starts the interactive flow for creating, importing, or installing a profile.
func (p *profiles) add() tea.Cmd {
	flow := p.kit.Flow(p.hub, "Add a profile")
	a := &adding{}
	ways := []tui.Choice{
		{ID: wayMake, Title: "Create", Detail: "Separate settings and sessions"},
		{ID: wayImport, Title: "Import a file", Detail: "Import an exported profile"},
		{ID: wayInstall, Title: "Install a distribution", Detail: "Install a profile from a Git URL or local folder"},
	}
	return flow.Pick("Choose how to add a profile.", ways, "", func(choice tui.Choice) tea.Cmd {
		a.way = choice.ID
		return p.askName(flow, a)
	})
}

// askName prompts for the new profile name (optional for imports and distributions, which can infer it).
func (p *profiles) askName(flow *tui.Flow, a *adding) tea.Cmd {
	field := cards.Field{ID: "name", Label: "Profile name", Required: a.way == wayMake, Help: "Lowercase letters, digits and dashes.",
		Check: p.checkName(a.way != wayMake)}
	return flow.Ask("", []cards.Field{field}, "Next", func(values map[string]string) tea.Cmd {
		a.name = strings.TrimSpace(values["name"])
		switch a.way {
		case wayImport:
			return p.askFile(flow, a)
		case wayInstall:
			return p.askSource(flow, a)
		}
		return p.askStart(flow, a)
	})
}

// checkName validates a proposed profile name, rejecting invalid or duplicate names.
func (p *profiles) checkName(optional bool) func(string) string {
	return func(typed string) string {
		typed = strings.TrimSpace(typed)
		if typed == "" && optional {
			return ""
		}
		canon, err := profile.Canon(typed)
		switch {
		case err != nil:
			return lang.Reason(err)
		case p.find(canon) != nil:
			return "Profile " + canon + " already exists."
		}
		return ""
	}
}

// askStart prompts for the initial configuration source when creating a new profile.
func (p *profiles) askStart(flow *tui.Flow, a *adding) tea.Cmd {
	starts := []tui.Choice{
		{ID: startNothing, Title: "Nothing", Detail: "Default settings and no keys"},
		{ID: startSettings, Title: "Settings and keys", Detail: "Copy settings, skills, sign-ins and keys"},
		{ID: startBare, Title: "Settings only", Detail: "Copy settings and skills without keys or sign-ins"},
		{ID: startAll, Title: "Full copy", Detail: "Copy settings, keys and files without session history"},
	}
	return flow.Pick("Starting point for "+a.name+".", starts, startNothing, func(choice tui.Choice) tea.Cmd {
		a.start = choice.ID
		if a.start == startNothing {
			return p.askSkills(flow, a)
		}
		bare := a.start == startBare
		if len(p.rows) < 2 {
			a.from = p.active().GetName()
			return p.askChannels(flow, a, bare)
		}
		var sources []tui.Choice
		for _, row := range p.rows {
			choice := tui.Choice{ID: row.GetName(), Title: label(row)}
			if row.GetActive() {
				choice.Detail = "Current terminal profile"
				sources = slices.Insert(sources, 0, choice)
				continue
			}
			sources = append(sources, choice)
		}
		return flow.Pick("Copy "+a.name+" from", sources, p.active().GetName(), func(choice tui.Choice) tea.Cmd {
			a.from = choice.ID
			return p.askChannels(flow, a, bare)
		})
	})
}

// askChannels asks whether to transfer chat app channels from the source profile before creating the copy.
func (p *profiles) askChannels(flow *tui.Flow, a *adding, bare bool) tea.Cmd {
	choices := []tui.Choice{
		{ID: "leave", Title: "Leave", Detail: "Bots stay with " + a.from},
		{ID: "take", Title: "Transfer", Detail: "Transfer bots, settings and access rules. Disable them in " + a.from + " first"},
	}
	return flow.PickVerb("Chat apps for "+a.name+".", choices, "leave", "Add", func(choice tui.Choice) tea.Cmd {
		a.channels = choice.ID == "take"
		return p.create(flow, a, bare, false)
	})
}

// askSkills prompts whether to include all built-in skills or only essential ones, then creates the profile.
func (p *profiles) askSkills(flow *tui.Flow, a *adding) tea.Cmd {
	choices := []tui.Choice{
		{ID: "all", Title: "Built-in skills", Detail: "All skills bundled with icebath"},
		{ID: "essential", Title: "Essential", Detail: "Only required skills; copy others later in /skills"},
	}
	return flow.PickVerb("Skills for "+a.name, choices, "all", "Add", func(choice tui.Choice) tea.Cmd {
		return p.create(flow, a, false, choice.ID == "essential")
	})
}

// create submits the profile creation request, creates its shell command, and finishes the flow.
func (p *profiles) create(flow *tui.Flow, a *adding, bare, essential bool) tea.Cmd {
	request := &profilev1.CreateRequest{Name: a.name, NoCredentials: bare || a.start == startNothing, NoSkills: essential}
	if a.start != startNothing {
		request.Clone, request.From, request.All, request.Channels = true, a.from, a.start == startAll, a.channels
	}
	p.hub.Busy("Adding " + a.name + "...")
	return tui.Call(p.hub, func() (made, error) {
		created, err := p.service.Create(p.kit.Env.Ctx, request)
		if err != nil {
			return made{}, err
		}
		name := created.GetProfile().GetName()
		command, failed := p.command(name)
		return made{name: name, told: append(append(created.GetSeeded(), created.GetNotes()...), command),
			failed: append(created.GetWarnings(), failed)}, nil
	}, func(m made) tea.Cmd {
		return p.added(flow, m.name, joined(append([]string{"Added " + m.name + "."}, m.told...)...), m.failed...)
	})
}

// made holds the result of creating/importing a profile and its shell command.
type made struct {
	name         string
	told, failed []string
}

// added closes the flow, selects the new profile, and displays completion or warning messages.
func (p *profiles) added(flow *tui.Flow, name, told string, failed ...string) tea.Cmd {
	p.hub.Quiet()
	said := p.hub.Done(told)
	if problems := joined(failed...); problems != "" {
		said = p.hub.Fail(joined(told, problems))
	}
	return tea.Batch(flow.End(), p.load(func() tea.Cmd {
		p.point(name)
		return nil
	}), said)
}

// askFile prompts for an exported profile archive path and imports it.
func (p *profiles) askFile(flow *tui.Flow, a *adding) tea.Cmd {
	field := cards.Field{ID: "file", Label: "File", Required: true, Path: cards.PathFile,
		Help: "Choose an exported profile (.tar.gz)."}
	return flow.Ask("", []cards.Field{field}, "Import", func(values map[string]string) tea.Cmd {
		path := fsx.ExpandHome(strings.TrimSpace(values["file"]))
		p.hub.Busy("Importing " + filepath.Base(path) + "...")
		return tui.Call(p.hub, func() (made, error) {
			data, err := os.ReadFile(path)
			if errors.Is(err, fs.ErrNotExist) {
				return made{}, errors.New("File not found: " + path + ".")
			}
			if err != nil {
				return made{}, err
			}
			imported, err := p.service.Import(p.kit.Env.Ctx, &profilev1.ImportRequest{Archive: data, Name: a.name})
			if err != nil {
				return made{}, err
			}
			command, failed := p.command(imported.GetName())
			return made{name: imported.GetName(), told: []string{command}, failed: []string{failed}}, nil
		}, func(m made) tea.Cmd {
			return p.added(flow, m.name, joined(append([]string{"Imported " + m.name + "."}, m.told...)...), m.failed...)
		})
	})
}

// askSource prompts for a distribution Git URL or local directory and displays the install plan.
func (p *profiles) askSource(flow *tui.Flow, a *adding) tea.Cmd {
	field := cards.Field{ID: "source", Label: "Distribution", Required: true, Path: cards.PathFolder,
		Help: "Enter a Git URL or choose a directory containing distribution.yaml."}
	return flow.Ask("", []cards.Field{field}, "Next", func(values map[string]string) tea.Cmd {
		typed := strings.TrimSpace(values["source"])
		p.hub.Busy("Reading the distribution...")
		type planned struct {
			plan   *profilev1.Plan
			source string
		}
		return tui.Call(p.hub, func() (planned, error) {
			// Send local paths as absolute paths; pass git URLs verbatim.
			source := typed
			if expanded := fsx.ExpandHome(typed); fsx.IsDir(expanded) {
				if abs, err := filepath.Abs(expanded); err == nil {
					source = abs
				}
			}
			response, err := p.service.Plan(p.kit.Env.Ctx, &profilev1.PlanRequest{Source: source, Name: a.name})
			return planned{plan: response.GetPlan(), source: source}, err
		}, func(found planned) tea.Cmd {
			p.hub.Quiet()
			return flow.Show(p.planPage(flow, found.plan, found.source, a.name))
		})
	})
}

// planLines formats the distribution install plan summary, overwrite warnings, and cron notice.
func planLines(plan *profilev1.Plan, w int, t theme.Theme) []string {
	var existing, cron []string
	if plan.GetExisting() {
		if plan.GetDistribution() {
			existing = append(existing, "A profile with this name already exists. Only this distribution's files will be replaced.")
		} else {
			existing = append(existing, render.Warm("A profile with this name already exists and is not a distribution. Its SOUL.md, "+
				"mcp.json, and matching skills or scheduled jobs will be replaced. Memories, sessions, sign-ins, and .env are preserved.", t))
		}
		// Fresh installs overwrite config.yaml; updates preserve it unless forced.
		if !plan.GetPreservesConfig() {
			existing = append(existing, render.Warm("Settings in config.yaml will be replaced with the distribution's copy if included.", t))
		}
	}
	if plan.GetHasCron() {
		cron = []string{render.Warm("Includes scheduled jobs that run while icebath is running (see /cron).", t)}
	}
	where := render.Facts([]render.Fact{{Label: "From", Value: plan.GetProvenance()}, {Label: "Goes to", Value: filepath.Clean(plan.GetTarget())}}, w, t)
	return render.Blocks(manifestLines(plan.GetManifest(), w, t), where, existing, cron)
}

// planPage builds the confirmation page for installing a distribution.
func (p *profiles) planPage(flow *tui.Flow, plan *profilev1.Plan, source, name string) *cards.Page {
	t := p.kit.Env.Theme
	m := plan.GetManifest()
	verb := "install"
	if plan.GetExisting() {
		verb = "replace"
	}
	install := func() tea.Cmd {
		p.hub.Busy("Installing " + m.GetName() + "...")
		type installing struct {
			plan *profilev1.Plan
			// Server note about the created shell command, or failure message if creation failed.
			command, failed string
		}
		return tui.Call(p.hub, func() (installing, error) {
			installed, err := p.service.Install(p.kit.Env.Ctx, &profilev1.InstallRequest{Source: source, Name: name, Force: plan.GetExisting()})
			if err != nil {
				return installing{}, err
			}
			command, failed := p.command(filepath.Base(installed.GetPlan().GetTarget()))
			return installing{plan: installed.GetPlan(), command: command, failed: failed}, nil
		}, func(i installing) tea.Cmd {
			done := i.plan
			told := "Installed " + done.GetManifest().GetName() + version(done.GetManifest().GetVersion()) + "."
			if len(done.GetManifest().GetEnv()) > 0 {
				told += " Fill in .env.EXAMPLE in " + filepath.Clean(done.GetTarget()) + " and save it as .env."
			}
			if done.GetHasCron() {
				told += " Included scheduled jobs run while icebath is running (see /cron)."
			}
			return p.added(flow, filepath.Base(done.GetTarget()), joined(told, i.command), i.failed)
		})
	}
	var page *cards.Page
	page = cards.NewPage(p.kit.Env, cards.PageSpec{
		Title:   "Add a profile",
		Key:     "install:" + m.GetName(),
		Lines:   func(w int) []string { return planLines(plan, w, t) },
		Context: cards.HubContext,
		Hints:   func(*cards.Page) []wm.Hint { return []wm.Hint{{Action: "hub.use", Label: verb}} },
		Actions: map[string]func(*cards.Page) tea.Cmd{
			"hub.use": func(*cards.Page) tea.Cmd {
				if !plan.GetExisting() {
					return install()
				}
				page.Confirm(cards.Question{Text: "Replace " + filepath.Base(plan.GetTarget()) + " with " + m.GetName() + "? Distribution files " +
					"will be overwritten, while your sessions, memories, and keys stay.", Verb: "Replace"}, install)
				return nil
			},
		},
	})
	return page
}
