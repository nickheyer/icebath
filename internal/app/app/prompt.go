package app

import (
	"strconv"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/app"
	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// Screen that hands the box a message is typed in its settings as they change, by the names the cards read them by: how long a paste is
// before it folds into a chip, and whether the message put aside last comes back after a send
func promptScreen() tui.Screen {
	// A bound as a whole number, the default for a value that reads as none
	bound := func(name string, fallback int) func(*tui.Kit, string) tea.Cmd {
		return func(kit *tui.Kit, value string) tea.Cmd {
			n := fallback
			if yaml.Unmarshal([]byte(value), &n) != nil || n < 0 {
				n = fallback
			}
			return kit.Set(name, strconv.Itoa(n))
		}
	}
	return tui.Screen{ID: "messagebox", Follows: map[string]func(*tui.Kit, string) tea.Cmd{
		appconfig.FoldLines:      bound(cards.FoldLines, cards.DefaultFoldLines),
		appconfig.FoldCharacters: bound(cards.FoldCharacters, cards.DefaultFoldCharacters),
		appconfig.StashReturn: func(kit *tui.Kit, value string) tea.Cmd {
			return kit.Set(cards.StashReturn, strconv.FormatBool(app.On(value)))
		},
	}}
}
