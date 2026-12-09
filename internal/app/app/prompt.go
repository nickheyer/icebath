package app

import (
	"strconv"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/app"
	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/pkg/pasted"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// promptScreen returns the screen that passes the message box settings to the cards when they change, under the names the cards read: the
// paste size where a paste folds into a chip, and whether the last stashed draft comes back after a send
func promptScreen() tui.Screen {
	// Reads a bound as a whole number, and uses the default when the value has no number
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
		appconfig.FoldLines:      bound(cards.FoldLines, pasted.DefaultFoldLines),
		appconfig.FoldCharacters: bound(cards.FoldCharacters, pasted.DefaultFoldCharacters),
		appconfig.StashReturn: func(kit *tui.Kit, value string) tea.Cmd {
			return kit.Set(cards.StashReturn, strconv.FormatBool(app.On(value)))
		},
	}}
}
