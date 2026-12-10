// Package app implements the Programs settings screen for managing downloaded tools, Python package sets, run history, and profile options.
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

// Screen identifies the Programs settings screen.
const Screen = "programs"

// Keymap contexts for the variables and log views.
const (
	variablesContext = "programs.variables"
	logContext       = "programs.log"
)

var actions = []keys.Action{
	{ID: "programs.copy", Context: variablesContext, Label: "copy", Doc: "Copy the variables", Default: []string{"c"}},
	{ID: "programs.path", Context: logContext, Label: "copy", Doc: "Copy the log file path", Default: []string{"c"}},
}

// Program defines custom action rows that a feature adds to a managed program's detail page.
type Program struct {
	// Name identifies the target program or Python package set
	Name    string
	Actions []Action
}

// Action defines a custom action row for a managed program page.
type Action struct {
	// Title, About, and Verb specify the row label, summary, and button text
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

// Programs collects custom program actions registered by features.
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
		Short:   "Install and repair managed programs",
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

// programPages builds searchable settings entries for each managed program.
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

// Page provides a custom action handler with the UI kit and active profile.
type Page struct {
	Kit     *tui.Kit
	Profile string
}

// page manages the Programs screen state for a single profile.
type page struct {
	kit      *tui.Kit
	service  packagesv1connect.PackageServiceClient
	settings configv1connect.ConfigServiceClient
	// profile is the selected profile (empty uses the active profile)
	profile string
	// added maps program names to custom feature actions
	added   map[string][]Action
	hub     *cards.Hub
	list    *cards.List
	options *configapp.Rows
	// programs caches the latest sorted program list
	programs []*packagesv1.Program
	loaded   bool
	err      error
	// upkeep caches global action rows, while rows and shown track rendered table cells to skip redundant refreshes
	upkeep []*job
	rows   []row
	shown  [][]string
	// views tracks open lists so they refresh together after program updates
	views cards.Watched
}

// load fetches programs and profile options concurrently, then refreshes open views and runs then.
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
		note = p.hub.Busy("Loading programs...")
	}
	read := tui.Async(func() func() tea.Cmd {
		listed, err := p.service.List(p.kit.Env.Ctx, &packagesv1.ListRequest{Profile: p.profile})
		return func() tea.Cmd {
			if busy {
				p.hub.Over(note)
			}
			// Show an error toast if the failure is new or the user is actively waiting.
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

// sorted orders programs by owning feature and display title.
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

// program returns the cached program with the given name, or nil if absent.
func (p *page) program(name string) *packagesv1.Program {
	for _, program := range p.programs {
		if program.GetName() == name {
			return program
		}
	}
	return nil
}
