package doctor

import (
	"context"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/pictures"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/tty"
)

// drawnWithin is the maximum age of a window report about its terminal drawing that the doctor still judges
const drawnWithin = 30 * 24 * time.Hour

// graphics reports how each terminal on this computer draws images, and why, from the last report of each window. GNU screen blocks
// images, and tmux forwards kitty's images only to kitty and Ghostty while its allow-passthrough option is on. It also reports protocols
// that a terminal refused, an Images setting unsupported by a terminal, and terminals that did not report their image support.
func graphics(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	drawn := app.Drawn(cfg.Dir())
	mode := gfx.Mode(cfg.GetString(toolsconfig.InlineImages))
	if mode == pictures.Off {
		return []doctor.Finding{{Status: doctor.Note, Text: "Images are off, so no window draws them", Key: "off"}}, nil
	}
	here := tty.Identify(os.Getenv)
	var findings []doctor.Finding
	for _, key := range slices.Sorted(maps.Keys(drawn)) {
		g := drawn[key]
		if time.Since(g.At) > drawnWithin {
			continue
		}
		findings = append(findings, judged(ctx, cfg, g, mode, here)...)
	}
	if len(findings) == 0 {
		return []doctor.Finding{{Status: doctor.Note, Text: "No window has reported its terminal's image support yet", Key: "untold",
			Fix: "Open icebath in your terminal, then run the doctor again."}}, nil
	}
	return findings, nil
}

// judged returns the doctor findings for one terminal from the last report its window sent
func judged(ctx context.Context, cfg *config.Config, g app.Graphics, mode string, here tty.Identity) []doctor.Finding {
	key := g.Key()
	title := tty.Opening(g.Title)
	detail := key + ", reported " + g.At.Format(time.DateTime)
	switch {
	case g.Screen:
		return []doctor.Finding{{Status: doctor.Warn, Text: "GNU screen blocks images in " + g.Title, Detail: detail, Key: key,
			Fix: "Run icebath outside screen, or in tmux, to see images in pixels. Until then, images are drawn as text blocks."}}
	case g.Tmux && g.Terminal != "kitty" && g.Terminal != "ghostty":
		return []doctor.Finding{{Status: doctor.Note, Text: "tmux forwards only kitty's cell images, which " + g.Title + " does not support",
			Detail: detail, Key: key, Fix: "Run icebath outside tmux to see images in pixels. Until then, images are drawn as text blocks."}}
	case g.Tmux && here.Tmux && (here.Name == "kitty" || here.Name == "ghostty"):
		if kept, _ := passthrough(ctx, "images"); kept != nil {
			kept.Key = key + ":" + kept.Key
			return []doctor.Finding{*kept}
		}
	}
	var findings []doctor.Finding
	for _, refused := range g.Refused {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: title + " refused three " + refused + " images in a row",
			Detail: detail, Key: key + ":refused:" + refused,
			Fix: "Update the terminal, or choose another Images setting. icebath does not draw those images in it until it restarts."})
	}
	switch {
	case g.Mode == mode && mode != pictures.Auto && mode != pictures.Blocks && g.Way == pictures.WayBlocks:
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "The Images setting uses a method " + g.Title + " does not support",
			Detail: strings.TrimSuffix(g.Why, "."), Key: key + ":mode",
			Fix: "Set Images to Automatic, which picks the best method the terminal supports, or let the doctor do it.",
			Repair: func(context.Context) (string, error) {
				return "Images are set to Automatic.", cfg.Set(toolsconfig.InlineImages, pictures.Auto)
			}})
	case !g.Answered && !g.Tmux && g.Way == pictures.WayBlocks:
		findings = append(findings, doctor.Finding{Status: doctor.Note, Text: title + " did not report its image support",
			Detail: detail, Key: key + ":silent", Fix: "Use kitty, Ghostty, WezTerm, foot or iTerm2 to see images in pixels. Images are drawn as text " +
				"blocks in it."})
	case len(findings) == 0:
		findings = append(findings, doctor.Finding{Status: doctor.Good, Text: title + " draws images as " + gfx.WayWords(g.Way),
			Detail: strings.TrimSuffix(g.Why, "."), Key: key})
	}
	return findings
}
