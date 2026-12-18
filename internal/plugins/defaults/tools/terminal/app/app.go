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
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Leader-key actions for opening terminal windows and tabs
func leaderKeys() []keys.Action {
	return []keys.Action{
		keys.Leading("session", "open.terminal", "terminal", "Open a terminal in this space", "t"),
		keys.Leading("session", "open.terminal.tab", "terminal tab", "Open a terminal in a new tab", "T"),
	}
}

type screens struct{}

func Register(registry *app.Registry, views *toolsapp.Registry) {
	registry.Register(screens{})
	// Report running background processes in the exit summary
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
			// Register leader actions for both terminal window and tab screens here
			Actions: leaderKeys(),
			Pickers: map[string]tui.Picker{
				terminalconfig.PickShell: {Open: pickShell},
			},
			// Opens an interactive shell or runs the supplied command line in a new window
			Usage: "[command]",
			Open: func(kit *tui.Kit, line string) tea.Cmd {
				if line = strings.TrimSpace(line); line != "" {
					return kit.WM.OpenHere(kit.TerminalCommand(line))
				}
				return kit.WM.OpenHere(kit.Terminal())
			},
			// Restores interactive shell windows in their saved directory; single-command windows are not restored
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
					// Expand leading ~ for shell executable paths
					return kit.Set(cards.TerminalShell, fsx.ExpandHome(strings.TrimSpace(shell)))
				},
				terminalconfig.Scrollback: func(kit *tui.Kit, value string) tea.Cmd {
					rows := term.DefaultScrollback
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
			Short: "Open a shell in a new tab",
			Open:  func(kit *tui.Kit, _ string) tea.Cmd { return kit.WM.OpenTab(kit.Terminal()) },
		},
	}
}
