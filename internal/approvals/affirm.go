package approvals

import (
	"context"
	"strings"
)

// Affirmation describes a guarded user-requested action that requires confirmation before taking effect, such as selecting a high-cost model.
type Affirmation struct {
	// Title is the prompt heading, such as "Expensive model".
	Title string
	// Subject is the action shown in the prompt, such as "/model vendor/model-a".
	Subject string
	// Detail is the guard's explanation in complete sentences.
	Detail string
	// Key identifies the affirmed action consistently so duplicate pending prompts coalesce.
	Key string
	// Lasting is the label for the permanent-confirmation option, or empty if only single-use confirmation is offered.
	Lasting string
}

// Affirm prompts the user in the active session to confirm q. It returns Once, Always (when q.Lasting is non-empty), or Deny (including on
// timeout), with ok=true if a prompt was shown, or ("", false) in non-interactive contexts.
func (a *Approvals) Affirm(ctx context.Context, c Context, q Affirmation) (string, bool) {
	if c.Answer != nil || !a.present(c) {
		return "", false
	}
	choices := []Choice{{Once, "Go ahead"}}
	if strings.TrimSpace(q.Lasting) != "" {
		choices = append(choices, Choice{Always, q.Lasting})
	}
	choices = append(choices, Choice{Deny, "Keep what I had"})
	p := Prompt{Title: q.Title, Command: q.Subject, Description: q.Detail, Keys: []string{"affirm:" + q.Key}, Choices: choices, quiet: true}
	out := a.answered(ctx, c, p)
	switch out.choice {
	case Once, Always:
		return out.choice, true
	}
	return Deny, true
}

// Answerable reports whether the context supports interactive user prompts.
func (a *Approvals) Answerable(c Context) bool {
	return c.Answer == nil && a.present(c)
}
