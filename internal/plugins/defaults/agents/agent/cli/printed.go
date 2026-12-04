package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/charmbracelet/x/term"
	"go.yaml.in/yaml/v3"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/cli"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Width of the bars of the layout with bars, as alpha draws them
const barWidth = 40

// Width a run lays its transcript out at where the output is no terminal, or one that says no width
const unsizedWidth = 80

// How a run prints the replies of the agent and the tools it runs: the markup of a reply as Reply markup says on a terminal and as written
// anywhere else, and the transcript laid out as Transcript layout says, in color on a terminal that takes it
type printer struct {
	out, errs io.Writer
	markup    string
	layout    string
	// The output is a terminal, which shows color unless NO_COLOR is set, and how wide it is
	terminal, color bool
	width           int
	// What draws markup, and the style it draws in
	markdown *render.Markdown
	look     theme.Theme
	// Text of the reply being written that no block of it closed yet, and whether a reply's frame is open
	pending string
	open    bool
}

// The printer of a run to the output, reading the settings of the profile for how it prints. A setting that can't be read is its default
func printing(ctx context.Context, settings configv1connect.ConfigServiceClient, profile string, out, errs io.Writer) *printer {
	p := &printer{out: out, errs: errs, width: unsizedWidth, markdown: render.NewMarkdown(),
		markup: valueOf(ctx, settings, agentconfig.Markup, profile, agentconfig.MarkupStrip),
		layout: valueOf(ctx, settings, agentconfig.Layout, profile, agentconfig.LayoutModern)}
	if file, ok := out.(*os.File); ok && term.IsTerminal(file.Fd()) {
		_, noColor := os.LookupEnv("NO_COLOR")
		p.terminal, p.color = true, !noColor
		if width, _, err := term.GetSize(file.Fd()); err == nil && width > 0 {
			p.width = width
		}
	}
	// The style the app wears, the one for a light background where the app is set to light, the kit's own for a style it does not hold
	name := valueOf(ctx, settings, appconfig.Style, profile, theme.DefaultName)
	if valueOf(ctx, settings, appconfig.Mode, profile, appconfig.ModeAuto) == appconfig.ModeLight {
		name = valueOf(ctx, settings, appconfig.Light, profile, appconfig.LightDefault)
	}
	look, ok := theme.Named(name)
	if !ok {
		look, _ = theme.Named(theme.DefaultName)
	}
	p.look = look
	return p
}

// A setting of words as it is read for use, the fallback when it can't be read or is empty
func valueOf(ctx context.Context, settings configv1connect.ConfigServiceClient, key, profile, fallback string) string {
	setting, err := settings.Value(ctx, &configv1.ValueRequest{Key: key, Profile: profile, Raw: true})
	if err != nil || !setting.GetFound() {
		return fallback
	}
	var value any
	if yaml.Unmarshal([]byte(setting.GetJson()), &value) != nil {
		return fallback
	}
	text, _ := value.(string)
	return strs.Filled(text, fallback)
}

// The markup the printer shows: as written wherever the output is no terminal, otherwise as Reply markup says
func (p *printer) shown() string {
	if !p.terminal {
		return agentconfig.MarkupRaw
	}
	return p.markup
}

// Text in the colors given where the output shows them
func (p *printer) paint(text string, codes ...string) string {
	if !p.color {
		return text
	}
	return cli.Painted(text, codes...)
}

// A whole piece of markdown as the markup shows it: its marks taken out, drawn at the width in the style, or as written
func (p *printer) shape(markdown string) string {
	switch p.shown() {
	case agentconfig.MarkupStrip:
		return render.Unmarked(markdown)
	case agentconfig.MarkupRender:
		if strings.TrimSpace(markdown) == "" {
			return markdown
		}
		drawn := p.markdown.Render(markdown, p.width, p.look)
		// The blank lines that end a block stay, as the next block follows them
		return drawn + markdown[len(strings.TrimRight(markdown, "\n")):]
	}
	return markdown
}

// Opens the frame of a reply as the layout draws it: a bar and the title above it, or the rule that opens its box with the title in it
func (p *printer) opening() {
	if p.open {
		return
	}
	p.open = true
	if p.layout == agentconfig.LayoutClassic {
		title := "─ icebath "
		fmt.Fprintln(p.out, p.paint(title+strings.Repeat("─", max(p.width-len([]rune(title)), 0)), cli.Cyan))
		return
	}
	fmt.Fprintln(p.out)
	fmt.Fprintln(p.out, p.paint(strings.Repeat("─", barWidth), cli.Cyan))
	fmt.Fprintln(p.out, p.paint("icebath", cli.Bold, cli.Cyan))
}

// Text the reply being written grew by: printed as it comes where the markup is as written, otherwise block by block once later text can no
// longer change a block
func (p *printer) grew(text string) {
	if text == "" {
		return
	}
	p.opening()
	if p.shown() == agentconfig.MarkupRaw {
		fmt.Fprint(p.out, text)
		return
	}
	p.pending += text
	if end := render.Settled(p.pending); end > 0 {
		fmt.Fprint(p.out, p.shape(p.pending[:end]))
		p.pending = p.pending[end:]
	}
}

// Ends the reply being written: what is left of it printed, then its frame closed, a bar under it or the rule that closes its box
func (p *printer) ended() {
	if !p.open {
		return
	}
	rest := p.pending
	p.pending, p.open = "", false
	if rest != "" {
		fmt.Fprint(p.out, p.shape(rest))
	}
	fmt.Fprintln(p.out)
	if p.layout == agentconfig.LayoutClassic {
		fmt.Fprintln(p.out, p.paint(strings.Repeat("─", p.width), cli.Cyan))
		return
	}
	fmt.Fprintln(p.out, p.paint(strings.Repeat("─", barWidth), cli.Cyan))
}

// A reply that came whole rather than streamed, framed as one that streamed
func (p *printer) whole(text string) {
	p.grew(text)
	p.ended()
}

// A tool the agent calls, on the errors' stream: a mark before its name in the layout with bars, in the margin in the layout of boxes
func (p *printer) tool(name, arguments string) {
	if p.layout == agentconfig.LayoutClassic {
		fmt.Fprintf(p.errs, "  ┊ %s %s\n", name, strs.Clip(arguments, 120))
		return
	}
	fmt.Fprintf(p.errs, "%s %s %s\n", p.paint("●", cli.Cyan), p.paint(name, cli.Bold), strs.Clip(arguments, 120))
}

// The final reply alone, as a quiet run prints it: its markup as the printer shows it, with no frame
func (p *printer) final(text string) {
	fmt.Fprintln(p.out, strings.TrimRight(p.shape(text), "\n"))
}
