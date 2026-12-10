package auxiliary

import (
	"cmp"
	"strings"
)

// Prompt template of a one-shot call: the instructions and the input it makes from the variables given, such as a diff to write a commit
// message for. A template is code rather than text with fields, so a payload with braces passes through as it is
type Template struct {
	Name   string
	Render func(vars map[string]string) (instructions, input string)
}

// Registrant that brings prompt templates for one-shot calls besides its tasks, such as a plugin whose surface asks for one kind of text
type Templater interface {
	Registrant
	Templates() []Template
}

// Template returns the prompt template of the name: icebath's own first, then those the registrants bring in the order they registered.
// false when none has the name
func (c *Client) Template(name string) (Template, bool) {
	for _, template := range c.Tasks.templates() {
		if template.Name == name {
			return template, true
		}
	}
	return Template{}, false
}

// Prompt templates of the registry: icebath's own, then those of every registrant that brings some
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

// Name of icebath's own template for the commit message of staged changes
const commitTemplate = "commit_message"

// Instructions of the commit message template, as the model reads them
const commitInstructions = "You write git commit messages. Given a diff of staged changes, write ONE concise Conventional Commits " +
	"message describing what the change does and why.\n" +
	"Rules:\n" +
	"- Subject line: type(scope): summary — imperative mood, lower-case, no trailing period, ≤ 72 " +
	"characters. Types: feat, fix, refactor, perf, docs, test, build, chore, style, ci.\n" +
	"- Omit the scope if it isn't obvious.\n" +
	"- Add a short body (wrapped at ~72 cols) ONLY when the change needs explanation; skip it for " +
	"small/obvious changes.\n" +
	"- Describe the actual change, never restate the diff line-by-line.\n" +
	"- Return ONLY the commit message text — no quotes, no markdown fences, no preamble."

// The most characters the commit message template takes of the diff, of the recent commit subjects, and of a message the user turned down
const (
	mostDiff    = 12000
	mostRecent  = 1500
	mostAvoided = 1000
)

// commitMessage renders the commit message template from the variables diff, recent_commits, the subjects of the repository's recent
// commits whose style the message follows, and avoid, a message the user turned down that the new one must not repeat
func commitMessage(vars map[string]string) (string, string) {
	diff := clipped(vars["diff"], mostDiff)
	recent := clipped(vars["recent_commits"], mostRecent)
	var parts []string
	if strings.TrimFunc(recent, spacing) != "" {
		parts = append(parts, "Recent commit subjects from this repo (match their style/conventions):\n"+recent)
	}
	parts = append(parts, "Diff to describe:\n"+cmp.Or(diff, "(no textual diff available)"))
	// Asking again must give a new message even on a model that always samples the same answer, so the one turned down goes with the ask
	if avoid := clipped(strings.TrimFunc(vars["avoid"], spacing), mostAvoided); avoid != "" {
		parts = append(parts, "You already proposed the message below and the user wants a different one. Write a NEW message with "+
			"different wording (and, if reasonable, a different emphasis or scope framing) — do not repeat it:\n"+avoid)
	}
	return commitInstructions, strings.Join(parts, "\n\n")
}

// clipped returns the text cut to the limit in characters, with its trailing blank space dropped and a line that says it was cut, for a
// text over the limit. Any other text comes back as it is
func clipped(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return strings.TrimRightFunc(string(runes[:limit]), spacing) + "\n(truncated)"
}
