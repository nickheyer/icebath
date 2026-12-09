// Package app draws the memory screens in the terminal app: the agent notes with their pending writes, the outside memory services, and
// the journey screen that shows what the agent learned and when.
package app

import (
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/memory/v1/memoryv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"

	tea "charm.land/bubbletea/v2"
)

// Memory and Journey are the IDs for the memory screens
const (
	Memory  = "memory"
	Journey = "journey"
)

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := memoryv1connect.NewMemoryServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	return []tui.Screen{
		{
			ID:    Memory,
			Group: tui.GroupAbilities,
			Order: 55,
			Title: "Memory",
			Short: "See and change what the agent remembers",
			Slash: []string{"memory"},
			Usage: "[@profile] [notes|user|pending|approve <id>|reject <id>|approval on|off|<service>]",
			Area:  memoryconfig.Key,
			Pages: func(kit *tui.Kit, name string) []tui.Page { return memoryPages(kit, service, name) },
			Open: func(kit *tui.Kit, argument string) tea.Cmd {
				name, target := profile.Split(argument)
				return (&memoryPage{kit: kit, service: service, settings: settings, profile: name}).open(target)
			},
		},
		{
			ID:    Journey,
			Group: tui.GroupAbilities,
			Order: 57,
			Title: "Journey",
			Short: "See what the agent learned and when",
			Slash: []string{"journey", "learning", "memory-graph"},
			Usage: "[@profile] [timeline|list|skills|notes|<words to find>]",
			Where: map[string]string{journeyContext: "journey timeline and list"},
			Actions: []keys.Action{
				{ID: "journey.list", Context: journeyContext, Label: "list", Doc: "Show what the agent learned as a list", Default: []string{"l"}},
				{ID: "journey.timeline", Context: journeyContext, Label: "timeline", Doc: "Show what the agent learned on its timeline",
					Default: []string{"t"}},
				{ID: "journey.play", Context: journeyContext, Label: "play", Doc: "Play the timeline from its first day to its last",
					Default: []string{"p"}},
			},
			Open: func(kit *tui.Kit, argument string) tea.Cmd {
				name, target := profile.Split(argument)
				return (&journeyPage{kit: kit, service: service, profile: name}).open(target)
			},
		},
	}
}
