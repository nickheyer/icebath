// Package app is the Programs settings page. It lists the programs and Python sets that icebath downloads for its features, grouped under
// the feature that needs each program, and lets the user install, check, update, pin and remove them. It also shows past runs and the
// options for the profile on screen. Every profile on this computer runs a single shared copy of each program, and each profile keeps its own
// list of the programs it removed and uses.
package app

import (
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	packagesconfig "github.com/nickheyer/icebath/v2/internal/packages/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	packagesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/packages/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/packages/v1/packagesv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

// Screen is the Programs screen ID
const Screen = "programs"

// Keymap contexts for the variables page and the log page
const (
	variablesContext = "programs.variables"
	logContext       = "programs.log"
)

var actions = []keys.Action{
	{ID: "programs.copy", Context: variablesContext, Label: "copy", Doc: "Copy the variables", Default: []string{"c"}},
	{ID: "programs.path", Context: logContext, Label: "copy", Doc: "Copy where the log is kept", Default: []string{"c"}},
}

// Program lists the rows a feature adds to the page for one of its programs, for work that only the feature can do, such as opening the
// place where the program is set up
type Program struct {
	// Name identifies the program or Python set that gets these rows
	Name    string
	Actions []Action
}

// Action is a row that a feature adds to the page for one of its programs
type Action struct {
	// One word on the row, what it does, and the word on its button
	Title, About, Verb string
	Run                func(p *Page) tea.Cmd
}

type Registrant interface {
	Programs(conn *connect.Client) []Program
}

type Registry struct {
	registrants []Registrant
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

func (r *Registry) Programs(conn *connect.Client) []Program {
	var programs []Program
	for _, registrant := range r.registrants {
		programs = append(programs, registrant.Programs(conn)...)
	}
	return programs
}

// Programs collects the rows that features add to the pages for their programs
type Programs struct {
	Registry
}

func New() *Programs {
	return &Programs{}
}

type screens struct {
	programs *Programs
}

func Register(host *app.App, programs *Programs) {
	host.Register(screens{programs: programs})
}

func (s screens) Screens(conn *connect.Client) []tui.Screen {
	service := packagesv1connect.NewPackageServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	added := map[string][]Action{}
	for _, program := range s.programs.Programs(conn) {
		added[program.Name] = append(added[program.Name], program.Actions...)
	}
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupApp,
		Order:   50,
		Title:   "Programs",
		Short:   "Install and repair the programs icebath downloads",
		Slash:   []string{"programs"},
		Usage:   "[<program>]",
		Area:    packagesconfig.Key,
		Actions: actions,
		Where:   map[string]string{variablesContext: "program variables", logContext: "program logs"},
		Pages:   func(kit *tui.Kit, _ string) []tui.Page { return programPages(kit, service) },
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			return (&page{kit: kit, service: service, settings: settings, profile: name, added: added}).open(strings.TrimSpace(rest))
		},
	}}
}

// One page found by a search of Settings for each program, read at once from the server
func programPages(kit *tui.Kit, service packagesv1connect.PackageServiceClient) []tui.Page {
	return tui.Remembered(Screen, func() []tui.Page {
		listed, err := service.List(kit.Env.Ctx, &packagesv1.ListRequest{})
		if err != nil {
			return nil
		}
		var pages []tui.Page
		for _, p := range listed.GetPrograms() {
			pages = append(pages, tui.Page{Title: p.GetTitle(), About: p.GetAbout(), Words: p.GetName() + " " + p.GetFeature(), Argument: p.GetName()})
		}
		return pages
	})
}

// Page gives a feature action the kit and the profile that the menu shows
type Page struct {
	Kit     *tui.Kit
	Profile string
}

// page is the Programs page: the programs on this computer, with the settings for one profile
type page struct {
	kit      *tui.Kit
	service  packagesv1connect.PackageServiceClient
	settings configv1connect.ConfigServiceClient
	// profile is the profile that the menu shows, and empty means the profile in use. It selects the options on the page and the settings
	// that downloads use
	profile string
	// added maps each program name to the rows that features add to the page for that program
	added   map[string][]Action
	hub     *cards.Hub
	list    *cards.List
	options *configapp.Rows
	// Programs as last read, by feature then by title
	programs []*packagesv1.Program
	loaded   bool
	err      error
	// upkeep has the jobs that act on every program, built once. rows has the rows from the last read, and shown has the cells that the list
	// got last. The list gets the same shown slice again while the rows and their cells stay equal
	upkeep []*job
	rows   []row
	shown  [][]string
	// views has the page list and the lists on pages opened above it. They redraw whenever the page reads the programs
	views cards.Watched
}

// load reads the programs and the options, showing a spinner while the user waits for the programs unless other page work already shows a
// spinner. When both are read, it redraws every list on the page and calls then, so then works on the rows on screen.
func (p *page) load(busy bool, then func() tea.Cmd) tea.Cmd {
	waiting := 2
	done := func() tea.Cmd {
		if waiting--; waiting > 0 || then == nil || p.err != nil {
			return nil
		}
		return then()
	}
	busy = busy && !p.hub.Waiting()
	note := 0
	if busy {
		note = p.hub.Busy("Reading the programs...")
	}
	read := tui.Async(func() func() tea.Cmd {
		listed, err := p.service.List(p.kit.Env.Ctx, &packagesv1.ListRequest{Profile: p.profile})
		return func() tea.Cmd {
			if busy {
				p.hub.Over(note)
			}
			// A failed read raises a toast when the failure is new or the user waits on the read
			fresh := err != nil && (p.err == nil || lang.Reason(err) != lang.Reason(p.err))
			p.loaded, p.err = true, err
			if err == nil {
				p.programs = sorted(listed.GetPrograms())
			}
			p.views.Refresh()
			if fresh || (err != nil && busy) {
				return tea.Batch(p.hub.Fail(lang.Reason(err)), done())
			}
			return done()
		}
	})
	return tea.Batch(read, p.options.Load(done))
}

// Programs by the feature that needs them, then by what a user calls them
func sorted(programs []*packagesv1.Program) []*packagesv1.Program {
	out := slices.Clone(programs)
	slices.SortStableFunc(out, func(a, b *packagesv1.Program) int {
		if c := strings.Compare(a.GetFeature(), b.GetFeature()); c != 0 {
			return c
		}
		return strings.Compare(strings.ToLower(a.GetTitle()), strings.ToLower(b.GetTitle()))
	})
	return out
}

// program returns the program with that name from the last read, or nil when the program is gone
func (p *page) program(name string) *packagesv1.Program {
	for _, program := range p.programs {
		if program.GetName() == name {
			return program
		}
	}
	return nil
}
