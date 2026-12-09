package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/charmbracelet/x/term"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/cli"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Width of the bars in the layout with bars, which matches alpha
const barWidth = 40

// Width of the transcript when the output is not a terminal, or is a terminal that does not give its width
const unsizedWidth = 80

// printer prints a run's replies and tool calls. Reply markup decides how the markdown in a reply shows on a terminal, and anywhere else a
// reply prints as written. Transcript layout decides the frame around each reply, in color on a terminal that shows color.
type printer struct {
	out, errs io.Writer
	markup    string
	layout    string
	// The output is a terminal, which shows color unless NO_COLOR is set, and how wide it is
	terminal, color bool
	width           int
	// The drawing of markdown in the style the profile uses, set only when replies print drawn
	draw func(markdown string, width int) string
	// Text of the current reply that no closed block covers yet, and whether a reply's frame is open
	pending string
	open    bool
}

// printing reads how to print from the profile's settings and returns the printer for a run. A setting that can't be read takes its
// default.
func printing(ctx context.Context, conn *connect.Client, profile string, out, errs io.Writer) *printer {
	settings := configv1connect.NewConfigServiceClient(conn)
	p := &printer{out: out, errs: errs, width: unsizedWidth,
		markup: valueOf(ctx, settings, agentconfig.Markup, profile, agentconfig.MarkupStrip),
		layout: valueOf(ctx, settings, agentconfig.Layout, profile, agentconfig.LayoutModern)}
	if file, ok := out.(*os.File); ok && term.IsTerminal(file.Fd()) {
		_, noColor := os.LookupEnv("NO_COLOR")
		p.terminal, p.color = true, !noColor
		if width, _, err := term.GetSize(file.Fd()); err == nil && width > 0 {
			p.width = width
		}
	}
	// Only replies that print drawn need the style, so it is read only for them. A frontend draws in the profile's style, and the host
	// draws plain text without a frontend
	if p.shown() == agentconfig.MarkupRender {
		p.draw = cli.MarkdownOf(ctx).Styled(ctx, conn, profile)
	}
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

// shown returns the markup the printer shows: raw markup when the output is not a terminal, and the Reply markup setting on a terminal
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

// shape returns a complete piece of markdown the way the markup shows it: without its marks, drawn at the width, or as written
func (p *printer) shape(markdown string) string {
	switch p.shown() {
	case agentconfig.MarkupStrip:
		return strs.Unmarked(markdown)
	case agentconfig.MarkupRender:
		if strings.TrimSpace(markdown) == "" {
			return markdown
		}
		// The blank lines that end a block stay, because the next block follows them
		return p.draw(markdown, p.width) + markdown[len(strings.TrimRight(markdown, "\n")):]
	}
	return markdown
}

// opening opens a reply's frame in the transcript layout: a bar with the title under it, or the rule at the top of a box with the title in
// it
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

// grew takes more text of the current reply. Raw markup prints it at once, and any other markup prints block by block once later text can
// no longer change a block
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
	if end := strs.Settled(p.pending, 0); end > 0 {
		fmt.Fprint(p.out, p.shape(p.pending[:end]))
		p.pending = p.pending[end:]
	}
}

// ended prints the rest of the current reply and closes its frame: a bar under it, or the rule at the bottom of its box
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

// whole prints a reply that came complete instead of streamed, in the same frame as a streamed reply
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

// final prints only the final reply, for a quiet run: in the markup the printer shows, and without a frame
func (p *printer) final(text string) {
	fmt.Fprintln(p.out, strings.TrimRight(p.shape(text), "\n"))
}
