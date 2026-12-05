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
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Ways to add a profile, and how a new one starts
const (
	wayMake    = "make"
	wayImport  = "import"
	wayInstall = "install"

	startNothing  = "nothing"
	startSettings = "settings"
	startAll      = "all"
)

// What the flow of adding a profile has been told so far, and whether a copy takes the chat apps of the profile it copies
type adding struct {
	way, name, start, from string
	channels               bool
}

// Adds a profile in steps: how, then its name, then for a new one what it starts from, which profile it copies when there are several, and
// after a copy whether its keys and sign-ins come too and whether its chat apps do. For a file the file, for a distribution where it comes
// from and what it brings. The profile is made by the last step alone, with a shell command of its own, and is in hand on the list once it is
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

// Asks the name of the new profile: needed for a new one, otherwise the name the file or the distribution gives when left empty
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

// Why a name typed for a new profile can't be it, empty when it can: one a profile has already, or one no profile can have
func (p *profiles) checkName(optional bool) func(string) string {
	return func(typed string) string {
		typed = strings.TrimSpace(typed)
		if typed == "" && optional {
			return ""
		}
		canon, err := profile.Canon(typed)
		switch {
		case err != nil:
			return tui.Reason(err)
		case p.find(canon) != nil:
			return "There is a profile named " + canon + " already."
		}
		return ""
	}
}

// Asks what a new profile starts from, then the profile it copies when there is a choice of them
func (p *profiles) askStart(flow *tui.Flow, a *adding) tea.Cmd {
	starts := []tui.Choice{
		{ID: startNothing, Title: "Nothing", Detail: "Default settings and no keys"},
		{ID: startSettings, Title: "Settings copy", Detail: "A profile's settings, skills and extensions"},
		{ID: startAll, Title: "Full copy", Detail: "Copy a profile without its history"},
	}
	return flow.Pick("What "+a.name+" starts from.", starts, startNothing, func(choice tui.Choice) tea.Cmd {
		a.start = choice.ID
		if a.start == startNothing {
			return p.askSkills(flow, a)
		}
		if len(p.rows) < 2 {
			a.from = p.active().GetName()
			return p.askKeys(flow, a)
		}
		var sources []tui.Choice
		for _, row := range p.rows {
			choice := tui.Choice{ID: row.GetName(), Title: label(row)}
			if row.GetActive() {
				choice.Detail = "The profile this terminal uses"
				sources = slices.Insert(sources, 0, choice)
				continue
			}
			sources = append(sources, choice)
		}
		return flow.Pick("Copy "+a.name+" from", sources, p.active().GetName(), func(choice tui.Choice) tea.Cmd {
			a.from = choice.ID
			return p.askKeys(flow, a)
		})
	})
}

// askKeys asks whether a copy gets the source profile's keys and sign-ins, then asks about its chat apps
func (p *profiles) askKeys(flow *tui.Flow, a *adding) tea.Cmd {
	keys := []tui.Choice{
		{ID: "copy", Title: "Copy", Detail: "API keys and sign-ins from " + a.from + ", copied once"},
		{ID: "none", Title: "None", Detail: "No keys or sign-ins. Add them in the new profile"},
	}
	return flow.Pick("Keys and sign-ins for "+a.name+".", keys, "copy", func(choice tui.Choice) tea.Cmd {
		return p.askChannels(flow, a, choice.ID == "none")
	})
}

// askChannels asks whether a copy takes over the source profile's chat apps, then creates the copy. An app's bot answers one profile at a
// time, so a copy leaves the apps unless asked, and a transfer is refused while they are connected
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

// Asks whether a new profile starts with every built-in skill or only the essential ones, then makes it
func (p *profiles) askSkills(flow *tui.Flow, a *adding) tea.Cmd {
	choices := []tui.Choice{
		{ID: "all", Title: "Built-in skills", Detail: "Every skill that comes with icebath"},
		{ID: "essential", Title: "Essential", Detail: "Only the skills icebath needs. Copy the others later in /skills"},
	}
	return flow.PickVerb("Skills for "+a.name, choices, "all", "Add", func(choice tui.Choice) tea.Cmd {
		return p.create(flow, a, false, choice.ID == "essential")
	})
}

// Makes the profile the flow was told of, with a shell command of its own, ending the flow with it in hand and what was seeded in it told;
// a refusal is said under the step in view, which stays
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
		_, failed := profile.Command(name)
		return made{name: name, told: append(created.GetSeeded(), created.GetNotes()...), failed: append(created.GetWarnings(), failed)}, nil
	}, func(m made) tea.Cmd {
		return p.added(flow, m.name, joined(append([]string{"Added " + m.name + "."}, m.told...)...), m.failed...)
	})
}

// A profile just added with its shell command made: its name, what was seeded in it and noted of it, and what failed on the way
type made struct {
	name         string
	told, failed []string
}

// Ends the flow with the profile added in hand on the list, saying so and what failed on the way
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

// Asks for the file to import, then imports it
func (p *profiles) askFile(flow *tui.Flow, a *adding) tea.Cmd {
	field := cards.Field{ID: "file", Label: "File", Required: true, Path: cards.PathFile,
		Help: "Choose an exported profile (.tar.gz)."}
	return flow.Ask("", []cards.Field{field}, "Import", func(values map[string]string) tea.Cmd {
		path := fsx.ExpandHome(strings.TrimSpace(values["file"]))
		p.hub.Busy("Importing " + filepath.Base(path) + "...")
		return tui.Call(p.hub, func() (made, error) {
			data, err := os.ReadFile(path)
			if errors.Is(err, fs.ErrNotExist) {
				return made{}, errors.New("There is no file at " + path + ".")
			}
			if err != nil {
				return made{}, err
			}
			imported, err := p.service.Import(p.kit.Env.Ctx, &profilev1.ImportRequest{Archive: data, Name: a.name})
			if err != nil {
				return made{}, err
			}
			_, failed := profile.Command(imported.GetName())
			return made{name: imported.GetName(), failed: []string{failed}}, nil
		}, func(m made) tea.Cmd {
			return p.added(flow, m.name, "Imported "+m.name+".", m.failed...)
		})
	})
}

// Asks where the distribution comes from, then shows what installing it would do, as the last step
func (p *profiles) askSource(flow *tui.Flow, a *adding) tea.Cmd {
	field := cards.Field{ID: "source", Label: "Distribution", Required: true, Path: cards.PathFolder,
		Help: "Enter a Git URL or choose a folder containing distribution.yaml."}
	return flow.Ask("", []cards.Field{field}, "Next", func(values map[string]string) tea.Cmd {
		typed := strings.TrimSpace(values["source"])
		p.hub.Busy("Reading the distribution...")
		type planned struct {
			plan   *profilev1.Plan
			source string
		}
		return tui.Call(p.hub, func() (planned, error) {
			// A folder of this computer goes to the server whole, a git address as it was typed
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

// planLines returns an install's lines at width w: the distribution, where it comes from and goes, what it replaces, and the scheduled jobs
// it adds.
func planLines(plan *profilev1.Plan, w int, t theme.Theme) []string {
	var existing, cron []string
	if plan.GetExisting() {
		if plan.GetDistribution() {
			existing = append(existing, "A profile with that name already exists. Only this distribution's files are replaced.")
		} else {
			existing = append(existing, render.Warm("A profile with that name already exists, and it is not a distribution. Its SOUL.md, its "+
				"mcp.json, and any skill or scheduled job with a matching name are replaced. Your memories, sessions, sign-ins and keys file stay.", t))
		}
		// An install writes the distribution's settings over the profile's. Only an update leaves them
		if !plan.GetPreservesConfig() {
			existing = append(existing, render.Warm("Its settings in config.yaml are replaced with the distribution's when it brings them.", t))
		}
	}
	if plan.GetHasCron() {
		cron = []string{render.Warm("It brings scheduled jobs, which run on their schedules while icebath runs. They are in /cron.", t)}
	}
	where := render.Facts([]render.Fact{{Label: "From", Value: plan.GetProvenance()}, {Label: "Goes to", Value: filepath.Clean(plan.GetTarget())}}, w, t)
	return render.Blocks(manifestLines(plan.GetManifest(), w, t), where, existing, cron)
}

// planPage returns the last step of installing a distribution: what it would do, installed with enter, and a profile with that name
// replaced after a question. The flow ends with the selected profile and, when there is a next step, that step in the note.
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
			plan   *profilev1.Plan
			failed string
		}
		return tui.Call(p.hub, func() (installing, error) {
			installed, err := p.service.Install(p.kit.Env.Ctx, &profilev1.InstallRequest{Source: source, Name: name, Force: plan.GetExisting()})
			if err != nil {
				return installing{}, err
			}
			_, failed := profile.Command(filepath.Base(installed.GetPlan().GetTarget()))
			return installing{plan: installed.GetPlan(), failed: failed}, nil
		}, func(i installing) tea.Cmd {
			done := i.plan
			told := "Installed " + done.GetManifest().GetName() + version(done.GetManifest().GetVersion()) + "."
			if len(done.GetManifest().GetEnv()) > 0 {
				told += " It uses keys, so fill in .env.EXAMPLE in " + filepath.Clean(done.GetTarget()) + " and save it as .env."
			}
			if done.GetHasCron() {
				told += " It brought scheduled jobs, which run on their schedules while icebath runs. They are in /cron."
			}
			return p.added(flow, filepath.Base(done.GetTarget()), told, i.failed)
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
				page.Confirm(cards.Question{Text: "Replace " + filepath.Base(plan.GetTarget()) + " with " + m.GetName() + "? The distribution's files " +
					"are overwritten, and your sessions, memories and keys stay.", Verb: "Replace"}, install)
				return nil
			},
		},
	})
	return page
}
