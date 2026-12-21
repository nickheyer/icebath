package app

import (
	"cmp"
	"path/filepath"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	terminalconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/terminal/config"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// Choice ID for entering a custom shell command manually
const typeShell = "\x00"

// Opens a shell picker listing discovered system shells and a custom command option
func pickShell(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
	key := cmp.Or(ask.Key, terminalconfig.Shell)
	var current string
	yaml.Unmarshal([]byte(ask.Values[key]), &current)
	keep := func(value string) tea.Cmd { return ask.Done(map[string]string{key: strconv.Quote(value)}) }
	hub.Busy("Reading available shells...")
	return tui.Async(func() func() tea.Cmd {
		found := proc.Shells()
		return func() tea.Cmd {
			hub.Quiet()
			if !hub.Shown() {
				return nil
			}
			var choices []tui.Choice
			for _, path := range found {
				// Sanitize shell paths read from /etc/shells before display
				choices = append(choices, tui.Choice{ID: path, Title: plain(filepath.Base(path)), Detail: plain(path)})
			}
			choices = append(choices, tui.Choice{ID: typeShell, Title: "Type the command", Detail: "A custom shell or command with arguments"})
			return kit.PickAsked(hub, ask, cmp.Or(ask.Title, "Shell"), ask.Intro, "choose", choices, current, func(choice tui.Choice) tea.Cmd {
				if choice.ID != typeShell {
					return keep(choice.ID)
				}
				field := cards.Field{Label: "Shell", Value: current, Path: cards.PathProgram,
					Help: "The command that starts the shell, with its arguments."}
				return kit.Ask(hub, "Shell", field, "Save", func(text string) tea.Cmd { return keep(strings.TrimSpace(text)) })
			})
		}
	})
}
