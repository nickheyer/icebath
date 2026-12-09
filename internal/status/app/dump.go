package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	statusv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// dumpContext is the keymap context for the setup summary page.
const dumpContext = "system.summary"

// dump shows the profile setup summary on its own page: the text that the user pastes when asking for help. The page reads the summary
// again when the user shows or hides the key ends.
type dump struct {
	page *page
	view *cards.Page
	// text is the summary from the last read, and keys reports whether it shows the key ends
	text string
	keys bool
}

// summary opens the setup summary page over the report and reads the summary. When keys is true, the summary shows the key ends.
func (p *page) summary(keys bool) tea.Cmd {
	d := &dump{page: p, keys: keys}
	d.view = cards.NewPage(p.kit.Env, cards.PageSpec{
		Title:   "Setup summary",
		Key:     Screen + ".summary",
		Context: dumpContext,
		Lines:   d.lines,
		Actions: map[string]func(*cards.Page) tea.Cmd{
			"system.summarycopy": func(*cards.Page) tea.Cmd {
				if d.text == "" {
					return nil
				}
				return tea.Batch(clip.Copy(d.text), p.hub.Done("Copied the setup summary."))
			},
			"system.keys": func(*cards.Page) tea.Cmd {
				d.keys = !d.keys
				return d.read()
			},
		},
		Hints: func(*cards.Page) []wm.Hint {
			keys := "show keys"
			if d.keys {
				keys = "hide keys"
			}
			return []wm.Hint{{Action: "system.summarycopy", Label: "copy"}, {Action: "system.keys", Label: keys}}
		},
	})
	return tea.Batch(p.hub.Push(d.view), d.read())
}

// read reads the summary with the current key setting.
func (d *dump) read() tea.Cmd {
	p := d.page
	p.hub.Busy("Writing the setup summary...")
	keys := d.keys
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		response, err := p.service.Dump(p.kit.Env.Ctx, &statusv1.DumpRequest{Profile: p.profile, Keys: keys})
		return func() tea.Cmd {
			p.hub.Quiet()
			if err != nil {
				// The page keeps what it showed, and the toast says why the summary could not be written
				return p.hub.Fail(lang.Reason(err))
			}
			d.text = response.GetText()
			return nil
		}
	})
}

// lines returns the page's lines: the summary's purpose and whether it shows keys, then the summary itself, identical to the copied text.
func (d *dump) lines(w int) []string {
	t := d.page.kit.Env.Theme
	said := "Copy this and paste it where you ask for help. Keys and passwords only show as set, and anything else that looks like a secret is masked."
	if d.keys {
		said = "Keys show by their first and last four characters here, so share this only with someone you trust."
	}
	lines := []string{render.Dim(said, t)}
	if d.text == "" {
		return lines
	}
	return render.Blocks(lines, strings.Split(render.Untab(strings.TrimRight(d.text, "\n")), "\n"))
}
