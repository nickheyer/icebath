package app

import (
	"maps"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	packagesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/packages/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Page of the variables that let other programs run the installed programs of the names, every one when none are named, read as it opens,
// with a key that copies them
func (p *page) variables(title string, names []string) tea.Cmd {
	t := p.kit.Env.Theme
	var lines []string
	loaded := false
	var failure error
	view := cards.NewPage(p.kit.Env, cards.PageSpec{
		Title:   title,
		Key:     Screen + ":variables:" + strings.Join(names, ","),
		Context: variablesContext,
		Lines: func(int) []string {
			switch {
			case !loaded:
				return nil
			case failure != nil:
				return []string{render.Bad("The variables could not be read. "+strs.Full(tui.Reason(failure)), t)}
			case len(lines) == 0:
				return []string{"No installed program sets any variable."}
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
				return tea.Batch(clip.Copy(strings.Join(lines, "\n")), p.hub.Done("Copied the variables."))
			},
		},
	})
	p.hub.Busy("Reading the variables...")
	read := tui.Async(func() func() tea.Cmd {
		response, err := p.service.Env(p.kit.Env.Ctx, &packagesv1.EnvRequest{Names: names})
		return func() tea.Cmd {
			p.hub.Quiet()
			loaded = true
			if err != nil {
				failure = err
				return nil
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
