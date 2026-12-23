package auxiliary

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// oneShotTask is the default task name used by OneShot calls when Task is empty.
const oneShotTask = "title_generation"

// Default limits for OneShot calls when unset by the caller.
const (
	oneShotTokens      = 1024
	oneShotTemperature = 0.3
	oneShotTimeout     = time.Minute
)

// ErrNoPrompt is returned when a OneShot call has no template and no non-blank instructions or input.
var ErrNoPrompt = errors.New("A prompt template, instructions, or input is required.")

// UnknownTemplate is returned when a OneShot call references an unregistered prompt template.
type UnknownTemplate struct{ Name string }

func (e *UnknownTemplate) Error() string {
	return fmt.Sprintf("Unknown prompt template %q. Specify a built-in or plugin template.", e.Name)
}

// OneShot describes a stateless model call outside session history, either via a named template or raw instructions and input.
type OneShot struct {
	// Instructions form the system message when non-blank; Input forms the user message. Template overrides both.
	Instructions, Input string
	Template            string
	Vars                map[string]string
	// Task selects the helper task configuration when Route is nil (defaults to title_generation).
	Task string
	// MaxTokens caps response tokens (default 1024); Temperature sets sampling temperature (default 0.3).
	MaxTokens   int
	Temperature *float64
	// Timeout limits how long the call may run without output (default 1m).
	Timeout time.Duration
	// Route pins the call to a single route without fallback; nil uses the task's configured routes.
	Route *provider.Route
}

// OneShot runs the call, trims surrounding whitespace, and strips a single outer code fence.
func (c *Client) OneShot(ctx context.Context, o OneShot) (string, error) {
	instructions, input := o.Instructions, o.Input
	if o.Template != "" {
		template, ok := c.Template(o.Template)
		if !ok {
			return "", &UnknownTemplate{Name: o.Template}
		}
		instructions, input = template.Render(o.Vars)
	}
	system := ""
	if strings.TrimFunc(instructions, spacing) != "" {
		system = instructions
	}
	if system == "" && strings.TrimFunc(input, spacing) == "" {
		return "", ErrNoPrompt
	}
	temperature := oneShotTemperature
	if o.Temperature != nil {
		temperature = *o.Temperature
	}
	answer, err := c.Ask(ctx, Request{Task: cmp.Or(o.Task, oneShotTask), Messages: Prompt(system, input), MaxTokens: cmp.Or(o.MaxTokens, oneShotTokens),
		Temperature: &temperature, Timeout: cmp.Or(o.Timeout, oneShotTimeout), route: o.Route})
	if err != nil {
		return "", err
	}
	return Unfence(strings.TrimFunc(answer.Text, spacing)), nil
}

// Unfence strips a single outer Markdown code fence wrapping the entire text, returning other text unchanged.
func Unfence(text string) string {
	if !strings.HasPrefix(text, "```") {
		return text
	}
	lines := splitLines(text)
	if len(lines) >= 2 && strings.TrimFunc(lines[len(lines)-1], spacing) == "```" {
		return strings.TrimFunc(strings.Join(lines[1:len(lines)-1], "\n"), spacing)
	}
	return text
}

// splitLines splits text across standard and Unicode line breaks without adding a trailing empty line after a final terminator.
func splitLines(text string) []string {
	var lines []string
	start := 0
	for at := 0; at < len(text); {
		r, size := utf8.DecodeRuneInString(text[at:])
		switch r {
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			lines = append(lines, text[start:at])
			at += size
			start = at
		case '\r':
			lines = append(lines, text[start:at])
			at += size
			if at < len(text) && text[at] == '\n' {
				at++
			}
			start = at
		default:
			at += size
		}
	}
	if start < len(text) {
		lines = append(lines, text[start:])
	}
	return lines
}

// spacing reports whether r is Unicode whitespace or an ASCII separator (0x1c-0x1f).
func spacing(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}
