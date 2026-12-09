package app

import (
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
)

// Returns the kit picture for a picture in a tool result, or nil when the result has no picture or the window cannot draw pictures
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

// picture adds a picture's rows at the block's text column, up to the block's text width, drawn the way the terminal draws pictures and
// Images asks, space.Gap rows apart from the text above and under it at every density, because it is a box with an edge. A part that drew
// temporary rows while the picture was being laid out is drawn again when the picture is ready. A narrow span leaves the picture out. It
// reports whether it drew any rows.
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

// media adds each image that a user's message gave the model, drawn as a picture a block apart. It reports whether it drew any picture.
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
		// A picture without rows takes its gap back
		d.rows = d.rows[:before]
	}
	return drawn
}
