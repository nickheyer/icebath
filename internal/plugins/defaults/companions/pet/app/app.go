// The pet of the terminal app: the companion beside the window in view that reacts to what its session does, the Pets screen that lists,
// previews, installs, picks and removes pets, /pet, and /hatch with its page
package app

import (
	"strconv"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	petconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/config"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	petv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/pet/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
)

// Screens of the pets and of /hatch
const (
	Screen      = "pets"
	hatchScreen = "hatch"
)

// Keymap context of the Pets screen
const petsContext = "pets"

var petKeys = []keys.Action{
	{ID: "pets.show", Context: petsContext, Label: "show", Doc: "Show the highlighted pet beside the windows", Default: []string{"s"}},
	{ID: "pets.preview", Context: petsContext, Label: "preview", Doc: "Watch the highlighted pet go through its moves", Default: []string{"p"}},
	{ID: "pets.rename", Context: petsContext, Label: "rename", Doc: "Give the highlighted pet another title", Default: []string{"n"}},
	{ID: "pets.export", Context: petsContext, Label: "export", Doc: "Save the highlighted pet as a zip", Default: []string{"x"}},
	{ID: "pets.hatch", Context: petsContext, Label: "hatch", Doc: "Make a pet of your own from what you describe", Default: []string{"h"}},
}

// The screens of the pets and the companion of each terminal: one companion for each connection, which the screens and the windows of
// that terminal share
type screens struct {
	mu   sync.Mutex
	pets map[*connect.Client]*companion
}

func Register(registry *app.Registry, views *toolsapp.Registry) {
	s := &screens{pets: map[*connect.Client]*companion{}}
	registry.Register(s)
	views.Register(s)
}

// Companion of the terminal the connection is of, made the first time either the screens or the windows ask for it
func (s *screens) companion(conn *connect.Client) *companion {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.pets[conn]; ok {
		return c
	}
	c := newCompanion(conn)
	s.pets[conn] = c
	return c
}

func (*screens) Views() []toolsapp.View { return nil }

func (s *screens) Ambient(conn *connect.Client) toolsapp.Ambient { return s.companion(conn) }

func (s *screens) Screens(conn *connect.Client) []tui.Screen {
	c := s.companion(conn)
	follow := func(set func(value string)) func(kit *tui.Kit, value string) tea.Cmd {
		return func(kit *tui.Kit, value string) tea.Cmd {
			set(value)
			return c.changed()
		}
	}
	return []tui.Screen{
		{
			ID:      Screen,
			Group:   tui.GroupApp,
			Order:   30,
			Title:   "Pets",
			Short:   "The pet beside the windows: pick, install, preview and hatch pets",
			Slash:   []string{"pet", "pets"},
			Usage:   "[show|off|list|install <name or address>|<name>|size <n>|draw <way>|rename [name] <title>|remove [name]|export [name] [file]|info]",
			Actions: petKeys,
			Where:   map[string]string{petsContext: "Pets"},
			Start:   c.start,
			Follows: map[string]func(*tui.Kit, string) tea.Cmd{
				petconfig.Enabled: follow(c.set.enabled),
				petconfig.Chosen:  follow(c.set.chosen),
				petconfig.Drawing: follow(c.set.drawing),
				petconfig.Size:    follow(c.set.size),
				petconfig.Width:   follow(c.set.width),
				petconfig.Sleep:   follow(c.set.sleep),
				petconfig.Look:    follow(c.set.looking),
			},
			Pickers: map[string]tui.Picker{petconfig.PickPet: {Open: c.pick}},
			Open: func(kit *tui.Kit, argument string) tea.Cmd {
				return c.words(kit, strings.TrimSpace(argument))
			},
		},
		c.hatchScreen(),
	}
}

// Lists the installed pets to pick the one a setting names
func (c *companion) pick(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
	return tui.Call(hub, func() (*petv1.ListResponse, error) {
		return c.service.List(kit.Env.Ctx, &petv1.ListRequest{Profile: ask.Profile})
	}, func(listed *petv1.ListResponse) tea.Cmd {
		choices := append([]tui.Choice{}, ask.First...)
		for _, p := range listed.GetPets() {
			detail := p.GetDescription()
			if p.GetHatched() {
				detail = strings.TrimSpace("Hatched. " + detail)
			}
			choices = append(choices, tui.Choice{ID: p.GetName(), Title: p.GetTitle(), Detail: detail})
		}
		current, _ := tui.Held(ask.Values[ask.Key])
		return kit.PickAsked(hub, ask, ask.Title, ask.Intro, ask.Verb, choices, current, func(choice tui.Choice) tea.Cmd {
			return ask.Done(map[string]string{ask.Key: strconv.Quote(choice.ID)})
		})
	})
}
