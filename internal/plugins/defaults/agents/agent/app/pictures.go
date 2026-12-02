package app

import (
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
)

// The kit's picture of a picture a result holds, nil where the window has no terminal to draw it in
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

// Rows of a picture under the indent of a result, as large as a transcript lets a picture be, drawn as the terminal draws pictures and
// Images asks; a part that drew rows standing in for it while it is laid out is drawn again once it came ready. Whether it drew any
func (d *drawer) picture(p *gfx.Picture) bool {
	if p == nil || d.look.Plain {
		return false
	}
	cols, rows := p.Inline(d.w - 2)
	lines, ready := p.Rows(cols, rows, d.look.Surface)
	if !ready && d.part != nil {
		d.c.painted.pending[*d.part] = true
	}
	for _, line := range lines {
		d.add("  " + line)
	}
	return len(lines) > 0
}

// Rows of the images a message of the person handed the model, each drawn as a picture; whether any was drawn
func (d *drawer) media(message *sessionsv1.Message) bool {
	g := d.c.kit.Env.Graphics
	drawn := false
	for _, one := range message.GetMedia() {
		if g != nil && len(one.GetData()) > 0 && d.picture(g.Picture(one.GetData())) {
			drawn = true
		}
	}
	return drawn
}
