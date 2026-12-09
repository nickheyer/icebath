package cli

import (
	"context"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Markdown draws markdown for a terminal in the style a profile uses. With no frontend the host draws plain text: the marks come out, and
// the words and the lines stay. A frontend gives the host a styled drawing through Draw.
type Markdown interface {
	// Styled reads the style the profile uses through the connection once, and returns a drawing in that style. The drawing turns a
	// markdown text into the lines that a terminal shows at the given width, without the blank lines around them.
	Styled(ctx context.Context, conn *connect.Client, profile string) func(markdown string, width int) string
}

// Draw gives every command the drawing of markdown that a frontend offers, in place of plain text
func (c *CLI) Draw(markdown Markdown) {
	c.markdown = markdown
}

type markdownKey struct{}

// WithMarkdown returns a context that carries the drawing of markdown for the commands run under it
func WithMarkdown(ctx context.Context, markdown Markdown) context.Context {
	return context.WithValue(ctx, markdownKey{}, markdown)
}

// MarkdownOf returns the drawing of markdown that the context carries, and the plain drawing when no frontend gave the host a drawing
func MarkdownOf(ctx context.Context) Markdown {
	if markdown, ok := ctx.Value(markdownKey{}).(Markdown); ok {
		return markdown
	}
	return plain{}
}

// plain draws markdown as plain text for a command line with no frontend. It takes the marks out and keeps the words and the lines.
type plain struct{}

func (plain) Styled(context.Context, *connect.Client, string) func(markdown string, width int) string {
	return func(markdown string, _ int) string {
		return strings.Trim(strs.Unmarked(markdown), "\n")
	}
}
