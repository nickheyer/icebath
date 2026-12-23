package gateway

import (
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Mender is implemented by registrants that make files a reply sends, so a reply naming one under a path the model mangled still
// delivers it. A model can rewrite a reported path, such as a Windows path written back as a POSIX one, so the file it names is
// nowhere; the registrant recognizes its own file by name and returns where it really is.
type Mender interface {
	// Mend returns the real path of the file named, or "" when named is not one of the registrant's files.
	Mend(cfg *config.Config, named string) string
}

// menders returns every registered Mender.
func (g *Gateway) menders() []Mender {
	var out []Mender
	for _, registrant := range g.Registry.all() {
		if mender, ok := registrant.(Mender); ok {
			out = append(out, mender)
		}
	}
	return out
}

// mend rewrites each MEDIA: path in markdown that names no file to the real path a Mender knows for it. Only paths the reply already
// sends are touched: nothing is attached that the reply did not ask for, and every delivery check still runs on the mended path.
func (g *Gateway) mend(cfg *config.Config, markdown string) string {
	if !strings.Contains(markdown, "MEDIA:") {
		return markdown
	}
	menders := g.menders()
	if len(menders) == 0 {
		return markdown
	}
	return MediaTags(markdown, func(tag, named, cut string) string {
		if strings.Contains(named, "://") || fsx.IsFile(fsx.ExpandHome(named)) || cut != named && fsx.IsFile(fsx.ExpandHome(cut)) {
			return tag
		}
		for _, mender := range menders {
			for _, candidate := range []string{named, cut} {
				if real := mender.Mend(cfg, candidate); real != "" && real != candidate {
					return "MEDIA:" + quoted(real)
				}
			}
		}
		return tag
	})
}
