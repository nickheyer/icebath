package auxiliary

import (
	"cmp"
	"strings"
)

// Template defines a programmatic prompt template for one-shot calls.
type Template struct {
	Name   string
	Render func(vars map[string]string) (instructions, input string)
}

// Templater is a Registrant that also provides prompt templates for one-shot calls.
type Templater interface {
	Registrant
	Templates() []Template
}

// Template returns the named prompt template (built-in templates first, then registrants in registration order).
func (c *Client) Template(name string) (Template, bool) {
	for _, template := range c.Tasks.templates() {
		if template.Name == name {
			return template, true
		}
	}
	return Template{}, false
}

// templates returns all built-in and registrant-provided prompt templates.
func (r *Registry) templates() []Template {
	out := []Template{{Name: commitTemplate, Render: commitMessage}}
	if r == nil {
		return out
	}
	for _, registrant := range r.root().registrants {
		if templater, ok := registrant.(Templater); ok {
			out = append(out, templater.Templates()...)
		}
	}
	return out
}

// commitTemplate is the built-in template name for generating commit messages from staged diffs.
const commitTemplate = "commit_message"

// commitInstructions is the system prompt for commit_message.
const commitInstructions = "You write git commit messages. Given a diff of staged changes, write ONE concise Conventional Commits " +
	"message describing what the change does and why.\n" +
	"Rules:\n" +
	"- Subject line: type(scope): summary (imperative mood, lower-case, no trailing period, <= 72 " +
	"characters). Types: feat, fix, refactor, perf, docs, test, build, chore, style, ci.\n" +
	"- Omit the scope if it isn't obvious.\n" +
	"- Add a short body (wrapped at ~72 cols) ONLY when the change needs explanation; skip it for " +
	"small/obvious changes.\n" +
	"- Describe the actual change, never restate the diff line-by-line.\n" +
	"- Return ONLY the commit message text: no quotes, no markdown fences, no preamble."

// Character limits for commit_message inputs.
const (
	mostDiff    = 12000
	mostRecent  = 1500
	mostAvoided = 1000
)

// commitMessage renders commit_message using diff, recent_commits, and avoid variables.
func commitMessage(vars map[string]string) (string, string) {
	diff := clipped(vars["diff"], mostDiff)
	recent := clipped(vars["recent_commits"], mostRecent)
	var parts []string
	if strings.TrimFunc(recent, spacing) != "" {
		parts = append(parts, "Recent commit subjects from this repo (match their style/conventions):\n"+recent)
	}
	parts = append(parts, "Diff to describe:\n"+cmp.Or(diff, "(no textual diff available)"))
	// Include any rejected proposal so the model generates an alternative wording.
	if avoid := clipped(strings.TrimFunc(vars["avoid"], spacing), mostAvoided); avoid != "" {
		parts = append(parts, "You already proposed the message below and the user wants a different one. Write a NEW message with "+
			"different wording (and, if reasonable, a different emphasis or scope framing); do not repeat it:\n"+avoid)
	}
	return commitInstructions, strings.Join(parts, "\n\n")
}

// clipped truncates text to limit runes, trimming trailing whitespace and appending a truncation marker.
func clipped(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return strings.TrimRightFunc(string(runes[:limit]), spacing) + "\n(truncated)"
}
