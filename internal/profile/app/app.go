// Package app draws the Profiles page in the settings menu. The page lists the profiles and marks the profile this terminal uses, opens a
// page for each profile, adds a profile in steps and exports a profile. /profiles with a name switches this terminal to that profile, and
// /export exports a profile
package app

import (
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	profileconfig "github.com/nickheyer/icebath/v2/internal/profile/config"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

const (
	// Screen identifies the Profiles screen, the page for the profile settings area
	Screen = "profiles"
	// ExportScreen identifies the screen that exports a profile to an archive. /export opens it
	ExportScreen = "export"
)

// Arguments that open the Profiles page at a step: atExport exports the profile in use, atExportTo exports the profile and the file named
// after the prefix, split into words with shell quoting, atAdd adds a profile, and atProfile opens the page for the profile named after the
// prefix
const (
	atExport   = "export"
	atExportTo = "export:"
	atAdd      = "add"
	atProfile  = "profile:"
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
				pages := []tui.Page{{Title: "Add a profile", About: "Create, import or install a profile",
					Words: "new create import install distribution", Argument: atAdd}}
				listed, err := service.List(kit.Env.Ctx, &profilev1.ListRequest{})
				if err != nil {
					return pages
				}
				for _, row := range listed.GetProfiles() {
					pages = append(pages, tui.Page{Title: label(row), About: "The " + row.GetName() + " profile page",
						Argument: atProfile + row.GetName()})
				}
				return pages
			},
		},
		{
			ID:    Screen + ".command",
			Short: "Switch the terminal profile; use /profile for a single session",
			Slash: []string{"profiles"},
			Usage: "[<name>]",
			// Values offers each profile name while the user completes a /profiles line, with the profile label beside the name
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
			Usage: "[<profile>] [<file>]",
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
	// aliases maps each profile name to its shell command, read together with the profiles
	aliases map[string]string
	// Lists stacked over the first one, refreshed whenever the profiles are read
	views  cards.Watched
	loaded bool
	err    error
	// shown keeps the cells that the first view last gave its list, and listed keeps the profiles behind them. The view gives the list the
	// same slice again while the profiles and the cells are unchanged
	shown  [][]string
	listed []*profilev1.Profile
}

// label returns the text that lists show for a profile: the display name with the profile name in parentheses, or only the profile name
// when the profile has no separate display name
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
		return "Startup profile"
	}
	return ""
}

// elsewhere returns the sentence about other terminals that use the profile, shown before a rename or delete. It returns an empty string
// when no other terminal uses the profile
func elsewhere(row *profilev1.Profile) string {
	switch n := int(row.GetWindows()); {
	case n == 1:
		return "Another terminal uses " + row.GetName() + "."
	case n > 1:
		return strconv.Itoa(n) + " other terminals use " + row.GetName() + "."
	}
	return ""
}

// open shows the profiles hub with the active profile marked and a row to add a profile.
// When opened at export, the current profile's export opens over it.
func (p *profiles) open(target string) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Profiles",
		Glyph:   t.Glyphs.Profiles,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: []render.Column{{}, {}, {Flex: 1}},
		Rows: func() [][]string {
			rows := make([][]string, 0, len(p.rows)+1)
			for _, row := range p.rows {
				rows = append(rows, []string{p.kit.Mark(true, row.GetActive()), label(row), render.Dim(state(row), t)})
			}
			if p.loaded && p.err == nil {
				rows = append(rows, []string{"", "Add a profile", render.Dim(t.Glyphs.Forward, t)})
			}
			p.shown, p.listed = same(p.rows, p.listed, rows, p.shown), p.rows
			return p.shown
		},
		Detail: func(i int) []string {
			if row := p.at(i); row != nil {
				return p.details(row)
			}
			return []string{"Create, import or install a profile."}
		},
		Facts: func(i int) []render.Fact {
			if row := p.at(i); row != nil {
				return p.listFacts(row)
			}
			return nil
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "") },
		Free:  map[string]bool{"hub.add": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			row := p.at(i)
			if row == nil {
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
					if row.GetUnusable() != "" {
						return p.hub.Fail(row.GetUnusable())
					}
					return p.page(row.GetName())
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
				// The profiles listed stay while they are read again, with a busy note until they are
				note := p.hub.Busy("Reading the profiles...")
				return p.load(func() tea.Cmd {
					p.hub.Over(note)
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
			return p.hub.Fail("There is no profile " + name + ".")
		}
		return nil
	}))
}

// same returns the cells built now, or the earlier cells when the rows and their cells are unchanged. Returning the same slice tells a list
// that its content did not change, so the list skips filtering, measuring and asking for row panes again
func same[R comparable](rows, before []R, cells, was [][]string) [][]string {
	if was != nil && slices.Equal(rows, before) && slices.EqualFunc(cells, was, func(a, b []string) bool { return slices.Equal(a, b) }) {
		return was
	}
	return cells
}

// at returns the profile on row i in the first view, or nil when row i comes after the profile rows
func (p *profiles) at(i int) *profilev1.Profile {
	if i < 0 || i >= len(p.rows) {
		return nil
	}
	return p.rows[i]
}

// load reads the profiles and the shell commands that open them, draws every list again and runs then. A failed read raises a toast with
// the reason, which also ends the reading's busy note, and the profiles read before stay listed.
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
			case err != nil:
				return p.hub.Fail(lang.Reason(err))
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

// point moves the first view's cursor to the profile.
func (p *profiles) point(name string) {
	for i, row := range p.rows {
		if row.GetName() == name {
			p.list.Select(i)
		}
	}
}

// details returns the lines under the row about a profile: why it can't be used.
func (p *profiles) details(row *profilev1.Profile) []string {
	if unusable := row.GetUnusable(); unusable != "" {
		return []string{render.Warm(unusable, p.kit.Env.Theme)}
	}
	return nil
}

// listFacts returns a profile's labeled values under the list: its model, skills, folder, shell command, distribution and former names.
func (p *profiles) listFacts(row *profilev1.Profile) []render.Fact {
	model := row.GetModel()
	if model != "" && row.GetProvider() != "" {
		model += " · " + row.GetProvider()
	}
	dist := row.GetDistribution()
	return []render.Fact{{Label: "Model", Value: model}, {Label: "Skills", Value: strs.Number(float64(row.GetSkills()))},
		{Label: "Folder", Value: filepath.Clean(row.GetPath())}, {Label: "Shell command", Value: p.aliases[row.GetName()]},
		{Label: "Distribution", Value: dist}, {Label: "Was called", Value: strings.Join(row.GetPreviousNames(), ", ")}}
}

// use switches this terminal to the profile, then sends every screen the profile values for the settings that the screen follows. Other
// terminals keep their profile, and new terminals open with the startup profile
func (p *profiles) use(name string) tea.Cmd {
	if p.hub != nil && p.hub.Shown() {
		p.hub.Busy("Switching to " + name + "...")
	}
	// The screens are read here on the UI loop, which alone changes them, and their settings off it
	followed := tui.Followed(p.kit.Screens())
	return tui.Async(func() func() tea.Cmd {
		ctx := p.kit.Env.Ctx
		// A switch that would move this terminal off its own server during active work there fails and shows the reason
		if why := p.kit.Refuses(name, "", "switch"); why != "" {
			return func() tea.Cmd { return p.fail(why) }
		}
		used, err := p.service.Switch(ctx, &profilev1.SwitchRequest{Name: name})
		var values map[string]string
		if err == nil {
			// The values are read for the new profile by name, because this terminal's requests carry the new profile only after the screens
			// learn about the switch
			values = followedOf(ctx, p.settings, followed, used.GetProfile().GetName())
		}
		return func() tea.Cmd {
			if err != nil {
				return p.fail("This terminal did not switch to " + name + ". " + strs.Full(lang.Reason(err)))
			}
			now := used.GetProfile().GetName()
			told := "This terminal now uses " + now + ", and open sessions keep their profile."
			cmds := []tea.Cmd{p.kit.Changed(profileconfig.Active, strconv.Quote(now))}
			for key, value := range values {
				cmds = append(cmds, p.kit.Changed(key, value))
			}
			if p.hub != nil && p.hub.Shown() {
				return tea.Batch(append(cmds, p.hub.Done(told), p.load(nil))...)
			}
			return tea.Batch(append(cmds, wm.Notify(told, wm.Success))...)
		}
	})
}

// followedOf returns, for each setting that the screens follow, the YAML value that the profile uses with every reference resolved. The
// screens act on this value. A setting that cannot be read is left out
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
		return p.hub.Say("New terminals use the default profile unless another startup profile is selected.", cards.NoteInfo)
	case row.GetSticky():
		name = profile.Default
	}
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*profilev1.SetOpeningResponse, error) {
		return p.service.SetOpening(p.kit.Env.Ctx, &profilev1.SetOpeningRequest{Name: name})
	}, func(set *profilev1.SetOpeningResponse) tea.Cmd {
		told := "New terminals now open with " + set.GetProfile().GetName() + ", and open terminals keep their profile."
		if set.GetProfile().GetDefault() {
			told = "New terminals now open with the default profile."
		}
		return tea.Batch(p.load(nil), p.hub.Done(told))
	})
}

// fail raises a failure toast through the page's hub, which also ends its busy note, or directly when the profiles have no hub.
func (p *profiles) fail(text string) tea.Cmd {
	if p.hub != nil {
		return p.hub.Fail(text)
	}
	return wm.Notify(text, wm.Error)
}

// joined joins the sentences into one paragraph and skips empty sentences
func joined(sentences ...string) string {
	var out []string
	for _, said := range sentences {
		if said = strings.TrimSpace(said); said != "" {
			out = append(out, said)
		}
	}
	return strings.Join(out, " ")
}
