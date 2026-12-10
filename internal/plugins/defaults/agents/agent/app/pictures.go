package app

import (
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
)

// pictureOf loads a tool result's graphic from the terminal graphics manager, or nil.
func (d *drawer) pictureOf(p *toolsapp.Picture) *gfx.Picture {
	g := d.c.kit.Env.Graphics
	switch {
	case g == nil || p == nil:
		return nil
	case p.Encoded != "":
		return g.Encoded(p.Encoded)
	}
	return g.Picture(p.Data)
}

// picture renders an inline graphic at the block text column, deferring layout if async.
func (d *drawer) picture(p *gfx.Picture) bool {
	if p == nil || d.look.Plain || d.narrow() {
		return false
	}
	cols, rows := p.Inline(d.body())
	lines, ready := p.Rows(cols, rows, d.look.Surface)
	if !ready && d.part != nil {
		d.c.painted.pending[*d.part] = true
	}
	if len(lines) == 0 {
		return false
	}
	d.edge()
	pad := d.pad() + indent
	for _, line := range lines {
		d.rows = append(d.rows, row{text: pad + line, edge: true})
	}
	return true
}

// media renders image attachments on a user message, reporting whether any drew.
func (d *drawer) media(message *sessionsv1.Message) bool {
	g := d.c.kit.Env.Graphics
	drawn := false
	for _, one := range message.GetMedia() {
		if g == nil || len(one.GetData()) == 0 {
			continue
		}
		before := len(d.rows)
		d.gap()
		if d.picture(g.Picture(one.GetData())) {
			drawn = true
			continue
		}
		// Revert the gap if the image produced no rows.
		d.rows = d.rows[:before]
	}
	return drawn
}
