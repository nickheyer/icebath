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
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/tty"
)

// How long ago a window told what its terminal draws for the doctor still to judge it
const drawnWithin = 30 * 24 * time.Hour

// What the terminals of this computer draw and why that way was picked, as their windows last told: GNU screen, which passes no image on;
// tmux, which passes kitty's images on to kitty and Ghostty only while its allow-passthrough option is on; a protocol a terminal refused;
// Images set to a way a terminal does not draw; and a terminal that did not answer what it draws
func graphics(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	drawn := app.Drawn(cfg.Dir())
	mode := gfx.Mode(cfg.GetString(toolsconfig.InlineImages))
	if mode == gfx.ModeOff {
		return []doctor.Finding{{Status: doctor.Note, Text: "Images are set off, so no window draws one", Key: "off"}}, nil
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
		return []doctor.Finding{{Status: doctor.Note, Text: "No window has told what its terminal draws yet", Key: "untold",
			Fix: "Open icebath in your terminal, then ask the doctor again."}}, nil
	}
	return findings, nil
}

// What the doctor finds of one terminal as its window last told it
func judged(ctx context.Context, cfg *config.Config, g app.Graphics, mode string, here tty.Identity) []doctor.Finding {
	key := g.Key()
	title := tty.Opening(g.Title)
	detail := key + ", told " + g.At.Format(time.DateTime)
	switch {
	case g.Screen:
		return []doctor.Finding{{Status: doctor.Warn, Text: "GNU screen keeps images from " + g.Title, Detail: detail, Key: key,
			Fix: "Run icebath outside screen, or in tmux, to see images drawn in pixels. Text blocks are drawn meanwhile."}}
	case g.Tmux && g.Terminal != "kitty" && g.Terminal != "ghostty":
		return []doctor.Finding{{Status: doctor.Note, Text: "tmux passes on only kitty images drawn in cells, which " + g.Title + " does not take",
			Detail: detail, Key: key, Fix: "Run icebath outside tmux to see images drawn in pixels. Text blocks are drawn meanwhile."}}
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
			Fix: "Those are not drawn in it until icebath starts again. Update the terminal, or set Images to another way."})
	}
	switch {
	case g.Mode == mode && mode != gfx.ModeAuto && mode != gfx.ModeBlocks && g.Way == "blocks":
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Images are set to a way " + g.Title + " does not draw",
			Detail: strings.TrimSuffix(g.Why, "."), Key: key + ":mode",
			Fix: "Set Images to Automatic, which takes the best way the terminal answered, or let the doctor do it.",
			Repair: func(context.Context) (string, error) {
				return "Images are set to Automatic.", cfg.Set(toolsconfig.InlineImages, toolsconfig.ImagesAuto)
			}})
	case !g.Answered && !g.Tmux && g.Way == "blocks":
		findings = append(findings, doctor.Finding{Status: doctor.Note, Text: title + " did not answer what images it draws",
			Detail: detail, Key: key + ":silent", Fix: "Text blocks are drawn in it. A terminal of kitty, Ghostty, WezTerm, foot or iTerm2 draws " +
				"images in pixels."})
	case len(findings) == 0:
		findings = append(findings, doctor.Finding{Status: doctor.Good, Text: title + " draws images as " + gfx.WayWords(g.Way),
			Detail: strings.TrimSuffix(g.Why, "."), Key: key})
	}
	return findings
}
