// Package app implements the Profiles settings screen, per-profile action pages,
// creation/import/distribution flows, and /profiles and /export slash commands.
package app

import (
	"cmp"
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

// Sub-navigation targets for opening the Profiles screen at a specific action.
const (
	atExport   = "export"
	atExportTo = "export:"
	atAdd      = "add"
	atProfile  = "profile:"
)

type screens struct {
	host *app.App
}

func Register(host *app.App) {
	host.Register(screens{host: host})
}

func (s screens) Screens(conn *connect.Client) []tui.Screen {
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
				p := &profiles{host: s.host, kit: kit, service: service, settings: settings}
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
					pages = append(pages, tui.Page{Title: label(row), About: "Manage the " + row.GetName() + " profile",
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
			// Values provides profile name completions for /profiles.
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
				at, rest := profile.Split(argument)
				if name := cmp.Or(strings.TrimSpace(rest), at); name != "" {
					p := &profiles{host: s.host, kit: kit, service: service, settings: settings}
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
	host     *app.App
	kit      *tui.Kit
	service  profilev1connect.ProfileServiceClient
	settings configv1connect.ConfigServiceClient
	hub      *cards.Hub
	list     *cards.List
	rows     []*profilev1.Profile
	// defaultProfile records the server's canonical default profile name from ListResponse.
	defaultProfile string
	// Shell aliases mapped by profile name as reported by the server. Because aliases live in the server's
	// data directory, they may reside on a different host when attached to a remote server.
	aliases map[string][]*profilev1.ShellAlias
	// Secondary profile pages refreshed alongside the main list.
	views  cards.Watched
	loaded bool
	err    error
	// Cached rows and cells to avoid redundant list re-layout when unchanged.
	shown  [][]string
	listed []*profilev1.Profile
}

// label formats a profile's display name with its canonical name in parentheses if distinct.
func label(row *profilev1.Profile) string {
	return profile.Label(row.GetName(), row.GetDisplayName())
}

// state returns a brief status badge for a profile row.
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
				// Keep current rows visible while reloading in the background.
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
			return p.hub.Fail("Profile " + name + " does not exist.")
		}
		return nil
	}))
}

// same returns cells if rows or cells changed, or the cached slice was to avoid redundant list filtering and measurement.
func same[R comparable](rows, before []R, cells, was [][]string) [][]string {
	if was != nil && slices.Equal(rows, before) && slices.EqualFunc(cells, was, func(a, b []string) bool { return slices.Equal(a, b) }) {
		return was
	}
	return cells
}

// at returns the profile at row index i, or nil for non-profile rows.
func (p *profiles) at(i int) *profilev1.Profile {
	if i < 0 || i >= len(p.rows) {
		return nil
	}
	return p.rows[i]
}

// load fetches profiles and shell aliases, refreshes all views, and runs then on success.
func (p *profiles) load(then func() tea.Cmd) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		response, err := p.service.List(p.kit.Env.Ctx, &profilev1.ListRequest{})
		var listed *profilev1.AliasesResponse
		var aliasErr error
		if err == nil {
			listed, aliasErr = p.service.Aliases(p.kit.Env.Ctx, &profilev1.AliasesRequest{})
		}
		return func() tea.Cmd {
			p.err, p.loaded = err, true
			if err == nil {
				p.rows = response.GetProfiles()
				p.defaultProfile = cmp.Or(response.GetDefaultProfile(), profile.Default)
			}
			if err == nil && aliasErr == nil {
				p.aliases = map[string][]*profilev1.ShellAlias{}
				for _, alias := range listed.GetAliases() {
					p.aliases[alias.GetProfile()] = append(p.aliases[alias.GetProfile()], alias)
				}
			}
			p.list.Refresh()
			p.views.Refresh()
			switch {
			case err != nil:
				return p.hub.Fail(lang.Reason(err))
			case aliasErr != nil:
				// Keep showing the profiles with the last known shell aliases and warn that the alias list may be stale.
				failed := p.hub.Fail("Could not list the shell commands. " + strs.Full(lang.Reason(aliasErr)))
				if then == nil {
					return failed
				}
				return tea.Batch(then(), failed)
			case then == nil:
				return nil
			}
			return then()
		}
	})
}

// commands returns the names of the shell commands that open the profile name.
func (p *profiles) commands(name string) []string {
	out := make([]string, 0, len(p.aliases[name]))
	for _, alias := range p.aliases[name] {
		out = append(out, alias.GetAlias())
	}
	return out
}

// command creates a shell alias for profile name on the server. It returns the server's confirmation note
// (including PATH instructions when needed) or an error message if creation failed.
func (p *profiles) command(name string) (done, failed string) {
	made, err := p.service.Alias(p.kit.Env.Ctx, &profilev1.AliasRequest{Name: name})
	if err != nil {
		return "", "Shell command not created. " + strs.Full(lang.Reason(err))
	}
	return made.GetNote(), ""
}

// find returns the cached profile matching name, or nil if missing.
func (p *profiles) find(name string) *profilev1.Profile {
	for _, row := range p.rows {
		if row.GetName() == name {
			return row
		}
	}
	return nil
}

// active returns the currently active profile, falling back to the server's default profile.
func (p *profiles) active() *profilev1.Profile {
	for _, row := range p.rows {
		if row.GetActive() {
			return row
		}
	}
	return p.find(cmp.Or(p.defaultProfile, profile.Default))
}

// point moves the first view's cursor to the profile.
func (p *profiles) point(name string) {
	for i, row := range p.rows {
		if row.GetName() == name {
			p.list.Select(i)
		}
	}
}

// details returns the lines under the row about a profile: why it can't be used, and chat app credentials it shares with the default
// profile.
func (p *profiles) details(row *profilev1.Profile) []string {
	if unusable := row.GetUnusable(); unusable != "" {
		return []string{render.Warm(unusable, p.kit.Env.Theme)}
	}
	if shared := row.GetShared(); len(shared) > 0 {
		return []string{render.Warm(shares(row.GetName(), shared), p.kit.Env.Theme)}
	}
	return nil
}

// shares returns the warning for a profile whose chat app credentials are identical to the default profile's.
func shares(name string, shared []string) string {
	return profile.SharedWarning(name, profile.Default, shared)
}

// listFacts returns a profile's labeled values under the list: its model, skills, folder, shell command, distribution and former names.
func (p *profiles) listFacts(row *profilev1.Profile) []render.Fact {
	model := row.GetModel()
	if model != "" && row.GetProvider() != "" {
		model += " · " + row.GetProvider()
	}
	dist := row.GetDistribution()
	return []render.Fact{{Label: "Model", Value: model}, {Label: "Skills", Value: strs.Number(float64(row.GetSkills()))},
		{Label: "Folder", Value: filepath.Clean(row.GetPath())}, {Label: "Shell command", Value: strings.Join(p.commands(row.GetName()), ", ")},
		{Label: "Distribution", Value: dist}, {Label: "Was called", Value: strings.Join(row.GetPreviousNames(), ", ")}}
}

// use switches this terminal to profile name and broadcasts followed setting values to active screens.
func (p *profiles) use(name string) tea.Cmd {
	if p.hub != nil && p.hub.Shown() {
		p.hub.Busy("Switching to " + name + "...")
	}
	// Capture followed keys on the UI goroutine before running the RPC asynchronously.
	followed := tui.Followed(p.kit.Screens())
	return tui.Async(func() func() tea.Cmd {
		ctx := p.kit.Env.Ctx
		// Abort if active work on the current server blocks switching away.
		var why string
		if p.host != nil {
			why = p.host.CheckSwitch(ctx, name, "", "switch")
		} else {
			why = p.kit.Refuses(name, "", "switch")
		}
		if why != "" {
			return func() tea.Cmd { return p.fail(why) }
		}
		if ctx.Err() != nil {
			return func() tea.Cmd { return nil }
		}
		used, err := p.service.Switch(ctx, &profilev1.SwitchRequest{Name: name})
		var values map[string]string
		if err == nil {
			// Query followed setting values explicitly by profile name before screens update their active profile.
			values = followedOf(ctx, p.settings, followed, used.GetProfile().GetName())
		}
		return func() tea.Cmd {
			if err != nil {
				return p.fail("This terminal did not switch to " + name + ". " + strs.Full(lang.Reason(err)))
			}
			now := used.GetProfile().GetName()
			told := "This terminal switched to " + now + "; open sessions stay on their current profile."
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

// followedOf fetches resolved YAML values for each followed setting key on profile, omitting unreadable keys.
func followedOf(ctx context.Context, settings configv1connect.ConfigServiceClient, followed []string, profile string) map[string]string {
	values := map[string]string{}
	for _, key := range followed {
		if value, err := app.Used(ctx, settings, key, profile); err == nil {
			values[key] = value
		}
	}
	return values
}

// startup sets row as the default profile for new terminals (or resets to default if already sticky) and reloads the list.
func (p *profiles) startup(row *profilev1.Profile) tea.Cmd {
	name := row.GetName()
	switch {
	case row.GetSticky() && row.GetDefault():
		return p.hub.Say("New terminals use the default profile unless another startup profile is selected.", cards.NoteInfo)
	case row.GetSticky():
		name = cmp.Or(p.defaultProfile, profile.Default)
	}
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*profilev1.SetOpeningResponse, error) {
		return p.service.SetOpening(p.kit.Env.Ctx, &profilev1.SetOpeningRequest{Name: name})
	}, func(set *profilev1.SetOpeningResponse) tea.Cmd {
		told := "New terminals will open with " + set.GetProfile().GetName() + "; existing terminals stay on their current profile."
		if set.GetProfile().GetDefault() {
			told = "New terminals will open with the default profile."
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
