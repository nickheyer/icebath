package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	statusv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Keymap context of the page of the setup summary
const dumpContext = "system.summary"

// The setup summary of the profile on a page of its own: the text a user pastes when asking for help, read again with the ends of keys
// shown or hidden
type dump struct {
	page *page
	view *cards.Page
	// The summary as last read, whether it shows the ends of keys, and the reading going on
	text    string
	keys    bool
	reading bool
	err     error
}

// Opens the page of the setup summary over the report and reads the summary, the ends of its keys shown when asked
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
				return tea.Batch(clip.Copy(d.text), p.hub.Done("Copied the setup summary. Paste it where you ask for help."))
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

// Reads the summary as the page asks for it now
func (d *dump) read() tea.Cmd {
	p := d.page
	d.reading = true
	p.hub.Busy("Writing the setup summary...")
	keys := d.keys
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		response, err := p.service.Dump(p.kit.Env.Ctx, &statusv1.DumpRequest{Profile: p.profile, Keys: keys})
		return func() tea.Cmd {
			d.reading = false
			p.hub.Quiet()
			if err != nil {
				d.err = err
				return p.hub.Fail(tui.Reason(err))
			}
			d.text, d.err = response.GetText(), nil
			return nil
		}
	})
}

// Lines of the page: what the summary is for and whether it shows keys, then the summary itself as it is copied
func (d *dump) lines(w int) []string {
	t := d.page.kit.Env.Theme
	said := "Copy this and paste it where you ask for help. Keys and passwords only show as set, and anything else that looks like a secret is masked."
	if d.keys {
		said = "Keys show by their first and last four characters here, so share this only with someone you trust."
	}
	lines := strings.Split(render.Wrap(render.Dim(said, t), max(w, 1)), "\n")
	switch {
	case d.text == "" && d.reading:
		return lines
	case d.err != nil:
		return append(lines, "", render.Bad(tui.Reason(d.err), t))
	}
	return append(append(lines, ""), strings.Split(strings.TrimRight(d.text, "\n"), "\n")...)
}
