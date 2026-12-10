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

// barWidth is the separator bar width in the modern CLI layout.
const barWidth = 40

// unsizedWidth is the fallback transcript width when stdout is not a terminal or has no reported size.
const unsizedWidth = 80

// printer formats CLI replies and tool calls using the configured markup and layout settings.
type printer struct {
	out, errs io.Writer
	markup    string
	layout    string
	// terminal and color report whether stdout is a color-capable TTY; width is its column width.
	terminal, color bool
	width           int
	// draw renders styled markdown blocks when markup is MarkupRender.
	draw func(markdown string, width int) string
	// pending buffers incomplete markdown blocks; open tracks whether a reply frame is active.
	pending string
	open    bool
}

// printing creates a printer configured from profile CLI settings, falling back to defaults on read errors.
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
	// Resolve the markdown renderer only when formatted output is active.
	if p.shown() == agentconfig.MarkupRender {
		p.draw = cli.MarkdownOf(ctx).Styled(ctx, conn, profile)
	}
	return p
}

// valueOf reads an evaluated string setting, returning fallback if missing or empty.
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

// shown returns the effective markup mode (raw when stdout is not a terminal).
func (p *printer) shown() string {
	if !p.terminal {
		return agentconfig.MarkupRaw
	}
	return p.markup
}

// paint applies ANSI color codes when color output is enabled.
func (p *printer) paint(text string, codes ...string) string {
	if !p.color {
		return text
	}
	return cli.Painted(text, codes...)
}

// shape formats a complete markdown block according to the active markup mode.
func (p *printer) shape(markdown string) string {
	switch p.shown() {
	case agentconfig.MarkupStrip:
		return strs.Unmarked(markdown)
	case agentconfig.MarkupRender:
		if strings.TrimSpace(markdown) == "" {
			return markdown
		}
		// Preserve trailing newlines separating consecutive blocks.
		return p.draw(markdown, p.width) + markdown[len(strings.TrimRight(markdown, "\n")):]
	}
	return markdown
}

// opening prints the reply header if a frame is not already open.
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

// grew prints streamed reply text immediately in raw mode or per completed markdown block otherwise.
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

// ended flushes any buffered markdown text and closes the reply frame.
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

// whole prints an unstreamed reply inside the standard reply frame.
func (p *printer) whole(text string) {
	p.grew(text)
	p.ended()
}

// tool prints a formatted tool invocation line to stderr.
func (p *printer) tool(name, arguments string) {
	if p.layout == agentconfig.LayoutClassic {
		fmt.Fprintf(p.errs, "  ┊ %s %s\n", name, strs.Clip(arguments, 120))
		return
	}
	fmt.Fprintf(p.errs, "%s %s %s\n", p.paint("●", cli.Cyan), p.paint(name, cli.Bold), strs.Clip(arguments, 120))
}

// final prints the unframed final reply in quiet or one-shot mode.
func (p *printer) final(text string) {
	fmt.Fprintln(p.out, strings.TrimRight(p.shape(text), "\n"))
}
