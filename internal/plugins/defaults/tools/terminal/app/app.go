package app

import (
	"encoding/json"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/app"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/terminal/config"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Keys after the leader that open terminals, as alpha has them: in a window of its own, and as a tab of the window in hand
var leaderKeys = []keys.Action{
	keys.Leading("session", "open.terminal", "terminal", "Open a terminal in this space", "t"),
	keys.Leading("session", "open.terminal.tab", "terminal tab", "Open a terminal as a tab of this window", "T"),
}

type screens struct{}

func Register(registry *app.Registry, views *toolsapp.Registry) {
	registry.Register(screens{})
	// What the summary as the app quits says of the background processes left running (parting.go)
	registry.Register(&leftover{})
	views.Register(docks{})
	views.Register(lines{})
	views.Register(results{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	return []tui.Screen{
		processScreen(conn),
		{
			ID:    "terminal",
			Group: tui.GroupApp,
			Order: 20,
			Title: "New terminal",
			Short: "Open a shell in a new window",
			Slash: []string{"terminal"},
			// The tab is a screen of its own, so the keys after the leader of both come with the one that opens a window
			Actions: leaderKeys,
			Pickers: map[string]tui.Picker{
				terminalconfig.PickShell: {Open: pickShell},
			},
			// A shell, or the command line typed after /terminal run through the shell in a window of its own, as alpha's /terminal does
			Usage: "[command]",
			Open: func(kit *tui.Kit, line string) tea.Cmd {
				if line = strings.TrimSpace(line); line != "" {
					return kit.WM.OpenHere(kit.TerminalCommand(line))
				}
				return kit.WM.OpenHere(kit.Terminal())
			},
			// A shell of the windows the last run kept, a new one that starts in the folder the old one was in; a window that ran one command
			// keeps no state and does not come back
			Reopen: func(kit *tui.Kit, key string, state json.RawMessage) wm.Card {
				var kept struct {
					Dir string `json:"dir"`
				}
				if !strings.HasPrefix(key, "terminal:") || json.Unmarshal(state, &kept) != nil || kept.Dir == "" {
					return nil
				}
				return kit.Terminal()
			},
			Follows: map[string]func(*tui.Kit, string) tea.Cmd{
				terminalconfig.Shell: func(kit *tui.Kit, value string) tea.Cmd {
					var shell string
					yaml.Unmarshal([]byte(value), &shell)
					// A command that starts with ~ starts a program of the home folder, as everywhere else a path is read
					return kit.Set(cards.TerminalShell, fsx.ExpandHome(strings.TrimSpace(shell)))
				},
				terminalconfig.Scrollback: func(kit *tui.Kit, value string) tea.Cmd {
					rows := cards.DefaultScrollback
					yaml.Unmarshal([]byte(value), &rows)
					return kit.Set(cards.TerminalScrollback, strconv.Itoa(rows))
				},
			},
		},
		{
			ID:    "terminal.tab",
			Group: tui.GroupApp,
			Order: 30,
			Title: "New terminal tab",
			Short: "Open a shell in a new tab of this window",
			Open:  func(kit *tui.Kit, _ string) tea.Cmd { return kit.WM.OpenTab(kit.Terminal()) },
		},
	}
}
