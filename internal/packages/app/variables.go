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

// variables opens the page with the variables that other programs need to run the installed programs in names, or every installed program
// when names is empty. It reads the variables when the page opens and has a key that copies them
func (p *page) variables(title string, names []string) tea.Cmd {
	var lines []string
	loaded := false
	var failure error
	view := cards.NewPage(p.kit.Env, cards.PageSpec{
		Title:   title,
		Key:     Screen + ":variables:" + strings.Join(names, ","),
		Context: variablesContext,
		// A read that failed shows nothing on the page, because its toast says why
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
				return tea.Batch(clip.Copy(strings.Join(lines, "\n")), p.hub.Done("Copied the variables."))
			},
		},
	})
	note := p.hub.Busy("Reading the variables...")
	read := tui.Async(func() func() tea.Cmd {
		response, err := p.service.Env(p.kit.Env.Ctx, &packagesv1.EnvRequest{Names: names})
		return func() tea.Cmd {
			p.hub.Over(note)
			loaded = true
			if err != nil {
				failure = err
				return p.hub.Fail("The variables could not be read: " + strings.TrimSuffix(lang.Reason(err), ".") + ".")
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
