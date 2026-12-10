package app

import (
	"maps"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	packagesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/packages/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// variables opens a view listing environment variables for the named programs, or all installed programs if names is empty.
func (p *page) variables(title string, names []string) tea.Cmd {
	var lines []string
	loaded := false
	var failure error
	view := cards.NewPage(p.kit.Env, cards.PageSpec{
		Title:   title,
		Key:     Screen + ":variables:" + strings.Join(names, ","),
		Context: variablesContext,
		// Leave the view empty on error because the toast shows the failure reason.
		Lines: func(int) []string {
			switch {
			case !loaded || failure != nil:
				return nil
			case len(lines) == 0:
				return []string{"No variables yet."}
			}
			return lines
		},
		Hints: func(*cards.Page) []wm.Hint {
			if len(lines) == 0 {
				return []wm.Hint{}
			}
			return []wm.Hint{{Action: "programs.copy", Label: "copy"}}
		},
		Actions: map[string]func(*cards.Page) tea.Cmd{
			"programs.copy": func(*cards.Page) tea.Cmd {
				if len(lines) == 0 {
					return nil
				}
				return tea.Batch(clip.Copy(strings.Join(lines, "\n")), p.hub.Done("Copied environment variables."))
			},
		},
	})
	note := p.hub.Busy("Loading environment variables...")
	read := tui.Async(func() func() tea.Cmd {
		response, err := p.service.Env(p.kit.Env.Ctx, &packagesv1.EnvRequest{Names: names})
		return func() tea.Cmd {
			p.hub.Over(note)
			loaded = true
			if err != nil {
				failure = err
				return p.hub.Fail("Could not load environment variables: " + strings.TrimSuffix(lang.Reason(err), ".") + ".")
			}
			env := response.GetEnv()
			lines = nil
			for _, name := range slices.Sorted(maps.Keys(env)) {
				lines = append(lines, name+"="+env[name])
			}
			return nil
		}
	})
	return tea.Batch(p.hub.Push(view), read)
}
