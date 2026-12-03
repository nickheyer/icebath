// Page of Profiles in the settings menu: the profiles with the one this terminal uses marked, a profile's own page, adding one in steps,
// describing every profile and exporting one; /profiles with a name switches this terminal to it, and /export exports one
package app

import (
	"context"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	profileconfig "github.com/nickheyer/icebath/v2/internal/profile/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

const (
	// Screen of Profiles, the page of its area
	Screen = "profiles"
	// Export of a profile to an archive, opened by /export
	ExportScreen = "export"
)

// What the page of Profiles is opened at: the export of the profile in use, the export of the profile and to the file named after the prefix
// as a shell splits them, adding a profile, or the page of the profile named after the prefix
const (
	atExport   = "export"
	atExportTo = "export:"
	atAdd      = "add"
	atProfile  = "profile:"
)

// Rows of the first view after the profiles
const (
	rowAdd         = "add"
	rowDescribeAll = "describe-all"
)

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := profilev1connect.NewProfileServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	return []tui.Screen{
		{
			ID:    Screen,
			Group: tui.GroupApp,
			Order: 40,
			Title: "Profiles",
			Short: "Switch between separate sets of settings",
			Area:  profileconfig.Key,
			Open: func(kit *tui.Kit, argument string) tea.Cmd {
				_, target := profile.Split(argument)
				p := &profiles{kit: kit, service: service, settings: settings}
				return p.open(strings.TrimSpace(target))
			},
			Pages: func(kit *tui.Kit, _ string) []tui.Page {
				pages := []tui.Page{{Title: "Add a profile", About: "Make a profile, import one from a file, or install a ready-made one",
					Words: "new create import install distribution", Argument: atAdd}}
				listed, err := service.List(kit.Env.Ctx, &profilev1.ListRequest{})
				if err != nil {
					return pages
				}
				for _, row := range listed.GetProfiles() {
					pages = append(pages, tui.Page{Title: label(row), About: "The page of the profile " + row.GetName(), Words: row.GetDescription(),
						Argument: atProfile + row.GetName()})
				}
				return pages
			},
		},
		{
			ID:    Screen + ".command",
			Short: "Switch the profile this terminal uses; /profile switches the profile of one session",
			Slash: []string{"profiles"},
			Usage: "[name]",
			// The profiles /profiles switches to, as its line is completed, each by its name with what a person calls it
			Values: func(kit *tui.Kit, _ string, _ []string) []cards.Offer {
				listed, err := service.List(kit.Env.Ctx, &profilev1.ListRequest{})
				if err != nil {
					return nil
				}
				var out []cards.Offer
				for _, row := range listed.GetProfiles() {
					out = append(out, cards.Offer{Text: row.GetName(), Meta: label(row)})
				}
				return out
			},
			Open: func(kit *tui.Kit, argument string) tea.Cmd {
				if _, name := profile.Split(argument); name != "" {
					p := &profiles{kit: kit, service: service, settings: settings}
					return p.use(name)
				}
				return kit.Open(Screen, "")
			},
		},
		{
			ID:    ExportScreen,
			Short: "Save a profile to a file you can share",
			Slash: []string{"export"},
			Usage: "[profile] [file]",
			Open:  func(kit *tui.Kit, argument string) tea.Cmd { return exportSlash(kit, argument) },
		},
	}
}

type profiles struct {
	kit      *tui.Kit
	service  profilev1connect.ProfileServiceClient
	settings configv1connect.ConfigServiceClient
	hub      *cards.Hub
	list     *cards.List
	rows     []*profilev1.Profile
	// Shell command of each profile by its name, read with the profiles
	aliases map[string]string
	// Lists stacked over the first one, refreshed whenever the profiles are read
	views  cards.Watched
	loaded bool
	err    error
	// Cells of the first view as handed to its list last, and the profiles they were made of, handed again while those are the same and the
	// cells read the same
	shown  [][]string
	listed []*profilev1.Profile
}

// Name a profile shows under, its display name beside it when it has one
func label(row *profilev1.Profile) string {
	return profile.Label(row.GetName(), row.GetDisplayName())
}

// State of a profile in a word or two: a name that can't be used, the one this terminal uses, the terminals on it, or the one new
// terminals open with
func state(row *profilev1.Profile) string {
	switch {
	case row.GetUnusable() != "":
		return "Can't be used"
	case row.GetActive():
		return "This terminal"
	case row.GetWindows() > 0:
		return strs.Count(int(row.GetWindows()), "terminal")
	case row.GetSticky():
		return "Opens with it"
	}
	return ""
}

// Other terminals that use the profile, as said before a rename or delete: empty for none
func elsewhere(row *profilev1.Profile) string {
	switch n := int(row.GetWindows()); {
	case n == 1:
		return "Another terminal uses " + row.GetName() + "."
	case n > 1:
		return strconv.Itoa(n) + " other terminals use " + row.GetName() + "."
	}
	return ""
}

// The first view: what a profile is, the profiles with the one this terminal uses marked, the row that adds another and the one that
// describes them all; opened at export, the export of the profile in use opens over it as the job the person came for
func (p *profiles) open(target string) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Profiles",
		Glyph:   t.Glyphs.Profiles,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro:   func() []string { return []string{"A profile is a separate set of settings, providers and sessions."} },
		Columns: []render.Column{{}, {}, {Flex: 1}},
		Rows: func() [][]string {
			rows := make([][]string, 0, len(p.rows)+2)
			for _, row := range p.rows {
				rows = append(rows, []string{p.kit.Mark(true, row.GetActive()), label(row), render.Dim(state(row), t)})
			}
			if p.loaded && p.err == nil {
				rows = append(rows, []string{"", "Add a profile", render.Dim(t.Glyphs.Forward, t)}, []string{"", "Describe all", ""})
			}
			p.shown, p.listed = same(p.rows, p.listed, rows, p.shown), p.rows
			return p.shown
		},
		Detail: func(i int) []string {
			if row := p.at(i); row != nil {
				return p.details(row)
			}
			if p.extra(i) == rowDescribeAll {
				return []string{"The helper model writes what each profile is for, from its skills and model. Descriptions you wrote stay."}
			}
			return []string{"Make a profile, import one from a file, or install a ready-made one."}
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "") },
		Free:  map[string]bool{"hub.add": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			row := p.at(i)
			switch {
			case row == nil && p.extra(i) == rowDescribeAll:
				return []wm.Hint{{Action: "hub.use", Label: "describe"}}
			case row == nil:
				return []wm.Hint{{Action: "hub.use", Label: "add"}}
			}
			if row.GetUnusable() != "" {
				return []wm.Hint{{Action: "hub.rename", Label: "rename"}, {Action: "hub.remove", Label: "delete"}}
			}
			hints := []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "hub.rename", Label: "rename"}}
			if !row.GetDefault() && !row.GetActive() {
				hints = append(hints, wm.Hint{Action: "hub.remove", Label: "delete"})
			}
			return append(hints, wm.Hint{Action: "hub.add", Label: "add"})
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if row := p.at(i); row != nil {
					// A profile whose name can't be used is only renamed or deleted
					if row.GetUnusable() != "" {
						return p.hub.Fail(row.GetUnusable())
					}
					return p.page(row.GetName())
				}
				if p.extra(i) == rowDescribeAll {
					return p.describeAll()
				}
				return p.add()
			},
			"hub.add": func(*cards.List, int) tea.Cmd { return p.add() },
			"hub.rename": func(_ *cards.List, i int) tea.Cmd {
				if row := p.at(i); row != nil {
					return p.rename(row, nil)
				}
				return nil
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if row := p.at(i); row != nil {
					return p.remove(l, row, nil)
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				// The profiles listed stay while they are read again, a spinner under them until they are; a read that fails says why there
				p.hub.Busy("Reading the profiles...")
				return p.load(func() tea.Cmd {
					if p.hub.Waiting() {
						p.hub.Quiet()
					}
					return nil
				})
			},
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	return tea.Batch(cmd, p.load(func() tea.Cmd {
		exportTo, exporting := strings.CutPrefix(target, atExportTo)
		switch name, named := strings.CutPrefix(target, atProfile); {
		case target == atExport:
			p.hub.Direct()
			return p.export(p.active())
		case exporting:
			p.hub.Direct()
			return p.exportTo(exportTo)
		case target == atAdd:
			return p.add()
		case named && p.find(name).GetUnusable() != "":
			p.point(name)
			return p.hub.Fail(p.find(name).GetUnusable())
		case named && p.find(name) != nil:
			p.point(name)
			return p.page(name)
		case named:
			return p.hub.Fail("There is no profile named " + name + ".")
		}
		return nil
	}))
}

// Cells of rows as made now, or those made before when the rows are the same and their cells read the same: the very slice handed back
// again tells a list that nothing it shows changed, so it sifts, measures and asks for the panes of its rows nothing again
func same[R comparable](rows, before []R, cells, was [][]string) [][]string {
	if was != nil && slices.Equal(rows, before) && slices.EqualFunc(cells, was, func(a, b []string) bool { return slices.Equal(a, b) }) {
		return was
	}
	return cells
}

// Profile on row i of the first view, nil for the rows after the profiles
func (p *profiles) at(i int) *profilev1.Profile {
	if i < 0 || i >= len(p.rows) {
		return nil
	}
	return p.rows[i]
}

// Which row after the profiles row i of the first view is: the one that adds a profile, else the one that describes them all
func (p *profiles) extra(i int) string {
	if i == len(p.rows)+1 {
		return rowDescribeAll
	}
	return rowAdd
}

// Reads the profiles and the shell commands that open them, draws every list again and runs then
func (p *profiles) load(then func() tea.Cmd) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		response, err := p.service.List(p.kit.Env.Ctx, &profilev1.ListRequest{})
		aliases, aliasErr := profile.Aliases()
		return func() tea.Cmd {
			p.err, p.loaded = err, true
			if err == nil {
				p.rows = response.GetProfiles()
			}
			if aliasErr == nil {
				p.aliases = aliases
			}
			p.list.Refresh()
			p.views.Refresh()
			switch {
			case err != nil && (len(p.rows) > 0 || p.hub.Top() != p.list):
				// What was read before stays listed, so why it could not be read again goes under it; the first view with nothing to
				// list says why in place of its rows
				return p.hub.Fail(tui.Reason(err))
			case err != nil:
				// No spinner stays under the reason the first view shows in place of its rows
				if p.hub.Waiting() {
					p.hub.Quiet()
				}
				return nil
			case then == nil:
				return nil
			}
			return then()
		}
	})
}

// Profile with the name as last read, nil when it is gone
func (p *profiles) find(name string) *profilev1.Profile {
	for _, row := range p.rows {
		if row.GetName() == name {
			return row
		}
	}
	return nil
}

// The profile in use as last read
func (p *profiles) active() *profilev1.Profile {
	for _, row := range p.rows {
		if row.GetActive() {
			return row
		}
	}
	return p.find(profile.Default)
}

// Puts the cursor of the first view on the profile
func (p *profiles) point(name string) {
	for i, row := range p.rows {
		if row.GetName() == name {
			p.list.Select(i)
		}
	}
}

// Lines of what a profile is, under the row in hand: what it is for, then its model, skills, folder, shell command, distribution and former
// names
func (p *profiles) details(row *profilev1.Profile) []string {
	t := p.kit.Env.Theme
	var lines []string
	if unusable := row.GetUnusable(); unusable != "" {
		lines = append(lines, render.Warm(unusable, t))
	}
	if description := strings.TrimSpace(row.GetDescription()); description != "" {
		lines = append(lines, description)
	}
	var facts []string
	if model := row.GetModel(); model != "" {
		if row.GetProvider() != "" {
			model += " · " + row.GetProvider()
		}
		facts = append(facts, "Model: "+model)
	}
	facts = append(facts, strs.Count(int(row.GetSkills()), "skill"))
	lines = append(lines, render.Dim(strings.Join(facts, " · "), t), render.Dim("Folder: "+fsx.Tilde(row.GetPath()), t))
	if alias := p.aliases[row.GetName()]; alias != "" {
		lines = append(lines, render.Dim("Shell command: "+alias, t))
	}
	if row.GetDistribution() != "" {
		lines = append(lines, render.Dim("Installed from the distribution "+row.GetDistribution()+version(row.GetDistributionVersion())+".", t))
	}
	if previous := row.GetPreviousNames(); len(previous) > 0 {
		lines = append(lines, render.Dim("Was called "+strings.Join(previous, ", ")+".", t))
	}
	return lines
}

// Switches this terminal to the profile, then tells every screen the profile's values of the settings it follows. Other terminals keep
// their profile, and new terminals open with the profile Opens with names
func (p *profiles) use(name string) tea.Cmd {
	switching := "Switching to " + name + "..."
	var waiting tea.Cmd
	if p.hub != nil && p.hub.Shown() {
		p.hub.Busy(switching)
	} else {
		waiting = p.kit.WM.Toast(switching, wm.Info, wm.DefaultToastTTL)
	}
	// The screens are read here on the UI loop, which alone changes them, and their settings off it
	followed := tui.Followed(p.kit.Screens())
	return tea.Batch(waiting, tui.Async(func() func() tea.Cmd {
		ctx := p.kit.Env.Ctx
		// A switch that would move this terminal off its own server while work is under way there switches nothing and says why
		if why := p.kit.Refuses(name, "", "switch"); why != "" {
			return func() tea.Cmd { return p.fail(why) }
		}
		used, err := p.service.Switch(ctx, &profilev1.SwitchRequest{Name: name})
		var values map[string]string
		if err == nil {
			// Read on the new profile by name, since this terminal's requests name it only once the screens hear of the switch
			values = followedOf(ctx, p.settings, followed, used.GetProfile().GetName())
		}
		return func() tea.Cmd {
			if err != nil {
				return p.fail("This terminal did not switch to " + name + ". " + strs.Full(tui.Reason(err)))
			}
			now := used.GetProfile().GetName()
			told := "This terminal uses " + now + " now. Open sessions keep their profile."
			cmds := []tea.Cmd{p.kit.Changed(profileconfig.Active, strconv.Quote(now))}
			for key, value := range values {
				cmds = append(cmds, p.kit.Changed(key, value))
			}
			if p.hub != nil && p.hub.Shown() {
				return tea.Batch(append(cmds, p.hub.Done(told), p.load(nil))...)
			}
			return tea.Batch(append(cmds, p.kit.WM.Toast(told, wm.Success, wm.DefaultToastTTL))...)
		}
	}))
}

// Value as YAML of each setting the screens follow, as the profile has it and as it is read for use, which is what the screens act on; one
// that could not be read left out
func followedOf(ctx context.Context, settings configv1connect.ConfigServiceClient, followed []string, profile string) map[string]string {
	values := map[string]string{}
	for _, key := range followed {
		if value, err := app.Used(ctx, settings, key, profile); err == nil {
			values[key] = value
		}
	}
	return values
}

// Makes the profile the one new terminals open with, the default one when turned off, then reads the profiles again
func (p *profiles) startup(row *profilev1.Profile) tea.Cmd {
	name := row.GetName()
	switch {
	case row.GetSticky() && row.GetDefault():
		return p.hub.Say("New terminals open with the default profile while no other profile is set to.", cards.NoteInfo)
	case row.GetSticky():
		name = profile.Default
	}
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*profilev1.SetOpeningResponse, error) {
		return p.service.SetOpening(p.kit.Env.Ctx, &profilev1.SetOpeningRequest{Name: name})
	}, func(set *profilev1.SetOpeningResponse) tea.Cmd {
		told := "New terminals open with " + set.GetProfile().GetName() + " from now on. Open terminals keep their profile."
		if set.GetProfile().GetDefault() {
			told = "New terminals open with the default profile from now on."
		}
		return tea.Batch(p.load(nil), p.hub.Done(told))
	})
}

// Has the helper model describe every profile without a description a person wrote, one after another on a job page
func (p *profiles) describeAll() tea.Cmd {
	var names []string
	for _, row := range p.rows {
		if strings.TrimSpace(row.GetDescription()) == "" || row.GetDescriptionAuto() {
			names = append(names, row.GetName())
		}
	}
	if len(names) == 0 {
		return p.hub.Say("Every profile has a description you wrote.", cards.NoteInfo)
	}
	return p.kit.Job(p.hub, "Describing profiles", func(out tui.Output) tui.Outcome {
		var outcome tui.Outcome
		for _, name := range names {
			out.Status("The helper model is describing " + name + "...")
			response, err := p.service.Describe(p.kit.Env.Ctx, &profilev1.DescribeRequest{Name: name, Auto: true})
			if err != nil {
				if p.kit.Env.Ctx.Err() != nil {
					return tui.Outcome{Err: err}
				}
				outcome.Problems = true
				out.Line(name+": "+strs.Full(tui.Reason(err)), tui.ToneBad)
				continue
			}
			for _, described := range response.GetOutcomes() {
				if !described.GetOk() {
					outcome.Problems = true
					out.Line(described.GetName()+": "+strs.Full(described.GetReason()), tui.ToneBad)
					continue
				}
				out.Line(described.GetName()+": "+described.GetDescription(), tui.ToneGood)
			}
		}
		return outcome
	}, func() tea.Cmd { return p.load(nil) })
}

// Says why something failed under the page, or in a toast while it is not on screen
func (p *profiles) fail(text string) tea.Cmd {
	if p.hub != nil && p.hub.Shown() {
		return p.hub.Fail(text)
	}
	return p.kit.WM.Toast(text, wm.Error, wm.DefaultToastTTL)
}

// Sentences joined into one paragraph, empty ones left out
func joined(sentences ...string) string {
	var out []string
	for _, said := range sentences {
		if said = strings.TrimSpace(said); said != "" {
			out = append(out, said)
		}
	}
	return strings.Join(out, " ")
}
