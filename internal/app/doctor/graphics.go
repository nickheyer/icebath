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

// drawnWithin bounds how recent a terminal graphics report must be to evaluate.
const drawnWithin = 30 * 24 * time.Hour

// graphics inspects recent terminal graphics reports for multiplexer blocks, protocol refusals, and unsupported Images settings.
func graphics(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	drawn := app.Drawn(cfg.Dir())
	mode := gfx.Mode(cfg.GetString(toolsconfig.InlineImages))
	if mode == pictures.Off {
		return []doctor.Finding{{Status: doctor.Note, Text: "Image rendering is disabled", Key: "off"}}, nil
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
		return []doctor.Finding{{Status: doctor.Note, Text: "No terminal image support reports recorded yet", Key: "untold",
			Fix: "Launch icebath in your terminal, then re-run doctor."}}, nil
	}
	return findings, nil
}

// judged evaluates a single terminal's graphics report and returns findings.
func judged(ctx context.Context, cfg *config.Config, g app.Graphics, mode string, here tty.Identity) []doctor.Finding {
	key := g.Key()
	title := tty.Opening(g.Title)
	detail := key + ", reported " + g.At.Format(time.DateTime)
	switch {
	case g.Screen:
		return []doctor.Finding{{Status: doctor.Warn, Text: "GNU screen blocks images in " + g.Title, Detail: detail, Key: key,
			Fix: "Run icebath outside screen or in tmux for pixel graphics. Currently falling back to text blocks."}}
	case g.Tmux && g.Terminal != "kitty" && g.Terminal != "ghostty":
		return []doctor.Finding{{Status: doctor.Note, Text: "tmux only forwards kitty graphics, which " + g.Title + " does not support",
			Detail: detail, Key: key, Fix: "Run icebath outside tmux for pixel graphics. Currently falling back to text blocks."}}
	case g.Tmux && here.Tmux && (here.Name == "kitty" || here.Name == "ghostty"):
		if kept, _ := passthrough(ctx, "images"); kept != nil {
			kept.Key = key + ":" + kept.Key
			return []doctor.Finding{*kept}
		}
	}
	var findings []doctor.Finding
	for _, refused := range g.Refused {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: title + " rejected three consecutive " + refused + " images",
			Detail: detail, Key: key + ":refused:" + refused,
			Fix: "Update the terminal or change the Images setting. icebath disabled " + refused + " until restart."})
	}
	switch {
	case g.Mode == mode && mode != pictures.Auto && mode != pictures.Blocks && g.Way == pictures.WayBlocks:
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Images setting uses a protocol unsupported by " + g.Title,
			Detail: strings.TrimSuffix(g.Why, "."), Key: key + ":mode",
			Fix: "Set Images to Automatic or run doctor repair.",
			Repair: func(context.Context) (string, error) {
				return "Set Images to Automatic.", cfg.Set(toolsconfig.InlineImages, pictures.Auto)
			}})
	case !g.Answered && !g.Tmux && g.Way == pictures.WayBlocks:
		findings = append(findings, doctor.Finding{Status: doctor.Note, Text: title + " did not report image support",
			Detail: detail, Key: key + ":silent", Fix: "Use kitty, Ghostty, WezTerm, foot, or iTerm2 for pixel graphics. Currently falling back to text blocks."})
	case len(findings) == 0:
		findings = append(findings, doctor.Finding{Status: doctor.Good, Text: title + " renders images using " + gfx.WayWords(g.Way),
			Detail: strings.TrimSuffix(g.Why, "."), Key: key})
	}
	return findings
}
