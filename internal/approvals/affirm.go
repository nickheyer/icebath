package approvals

import (
	"context"
	"slices"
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

// Choosing describes a question a feature asks the person in a session, such as whether to approve a shell hook found waiting when a
// client opens the session.
type Choosing struct {
	// Title is the prompt heading, such as "Approve a shell hook".
	Title string
	// Subject is what the question is about, such as the command of the hook.
	Subject string
	// Detail explains the question in complete sentences.
	Detail string
	// Key identifies the question consistently so duplicate pending prompts coalesce.
	Key string
	// Choices lists the answers offered, each value Once, Session, Always or Deny, with Deny last.
	Choices []Choice
}

// Choose asks the person in the session of c to answer q. It returns the value of the choice they made, "" when the prompt timed out,
// was withdrawn, or reached no client that answers approval prompts, and ok=false when this context cannot show a prompt.
func (a *Approvals) Choose(ctx context.Context, c Context, q Choosing) (string, bool) {
	if c.Answer != nil || !a.present(c) {
		return "", false
	}
	p := Prompt{Title: q.Title, Command: q.Subject, Description: q.Detail, Keys: []string{"choose:" + q.Key}, Choices: q.Choices, quiet: true}
	out := a.answered(ctx, c, p)
	if !slices.ContainsFunc(q.Choices, func(choice Choice) bool { return choice.Value == out.choice }) {
		return "", true
	}
	return out.choice, true
}

// Answerable reports whether the context supports interactive user prompts.
func (a *Approvals) Answerable(c Context) bool {
	return c.Answer == nil && a.present(c)
}
