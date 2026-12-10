package cli

import (
	"context"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Markdown renders markdown for terminal output using a profile's theme, or strips formatting when no renderer is set.
type Markdown interface {
	// Styled returns a function that renders markdown to terminal lines wrapped to width, trimming outer blank lines.
	Styled(ctx context.Context, conn *connect.Client, profile string) func(markdown string, width int) string
}

// Draw configures the markdown renderer used by commands.
func (c *CLI) Draw(markdown Markdown) {
	c.markdown = markdown
}

type markdownKey struct{}

// WithMarkdown attaches a markdown renderer to ctx.
func WithMarkdown(ctx context.Context, markdown Markdown) context.Context {
	return context.WithValue(ctx, markdownKey{}, markdown)
}

// MarkdownOf returns the markdown renderer from ctx, or a plain-text fallback.
func MarkdownOf(ctx context.Context) Markdown {
	if markdown, ok := ctx.Value(markdownKey{}).(Markdown); ok {
		return markdown
	}
	return plain{}
}

// plain strips markdown formatting for CLI output without a renderer.
type plain struct{}

func (plain) Styled(context.Context, *connect.Client, string) func(markdown string, width int) string {
	return func(markdown string, _ int) string {
		return strings.Trim(strs.Unmarked(markdown), "\n")
	}
}
