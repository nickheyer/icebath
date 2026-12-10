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

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Task a one-shot runs on when it names none: the one session titles run on, whose model answers quickly and short. The sessions package
// names it too, and sits above this one
const oneShotTask = "title_generation"

// What a one-shot gets when it names none: the most tokens of its answer, its sampling temperature and its time limit
const (
	oneShotTokens      = 1024
	oneShotTemperature = 0.3
	oneShotTimeout     = time.Minute
)

// ErrNoPrompt is the refusal of a one-shot with no template, and with no instructions or input past blank space
var ErrNoPrompt = errors.New("A one-shot needs a template, instructions or input.")

// UnknownTemplate is the refusal of a one-shot that names a prompt template that nothing registered
type UnknownTemplate struct{ Name string }

func (e *UnknownTemplate) Error() string {
	return fmt.Sprintf("There is no prompt template named %s. Name one that icebath or a plugin brings.", e.Name)
}

// OneShot is one stateless model call outside any session's history: instructions and input, or a prompt template that makes them from
// variables, such as the commit message of a diff
type OneShot struct {
	// Instructions go to the model as its system message when they hold more than blank space, and Input as the user's message. A
	// Template wins over both
	Instructions, Input string
	Template            string
	Vars                map[string]string
	// Task is the helper task whose model answers when no Route is given, title_generation when empty
	Task string
	// MaxTokens caps the answer, 1024 when 0, and Temperature samples it, 0.3 when nil
	MaxTokens   int
	Temperature *float64
	// Timeout limits how long the call may go without output, a minute when 0
	Timeout time.Duration
	// Route is the route the call runs on alone, such as a session's own route without its fallback models. nil runs it on the task's
	// routes
	Route *provider.Route
}

// OneShot runs the call and returns the answer's text, or its reasoning when it gave no text, without a code fence that wraps it whole. It
// refuses with *UnknownTemplate for a template nothing registered and with ErrNoPrompt for a call with nothing to ask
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

// Unfence returns the text without one code fence that wraps it whole: a text that starts with a fence and whose last line is a fence alone
// comes back as the lines between them, blank space around them dropped. Any other text comes back as it is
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

// splitLines splits the text at every line boundary: a line feed, a carriage return with or without a line feed after it, a vertical tab, a
// form feed, the separators 0x1c to 0x1e, a next line, and the Unicode line and paragraph separators. A boundary at the end ends the last
// line rather than starting another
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

// spacing reports a character of the blank space around a text: a Unicode space or one of the separators 0x1c to 0x1f
func spacing(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}
