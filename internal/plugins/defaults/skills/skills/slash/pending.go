package slash

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/skills"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// What /skills takes in a chat app
const waitingUsage = "[pending|approve <id|all>|reject <id|all>|diff <id>|approval on|off]"

// What /skills says when asked what it takes
const waitingGuide = "/skills lists the changes to skills that wait for your approval: where nobody could approve a change as it was made, " +
	"such as in a scheduled job or a review, it waits rather than being lost or made unasked.\n" +
	"/skills approve <id> applies a change (and earlier changes to the same skill), /skills reject <id> drops it, all for every change, " +
	"/skills diff <id> shows what one would change, and /skills approval on or off asks before the agent changes skills, or not."

// /skills in a chat app: the writes of skills held for approval, and their answers
func (c *commands) waiting(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.answer(ctx, call))
}

func (c *commands) answer(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return "", err
	}
	if len(words) > 0 && slash.Helping(words[0].Text) || slash.Asked(words, 0) {
		return waitingGuide, nil
	}
	if call.Config == nil {
		return "", errors.New("/skills needs a session, and there isn't one here.")
	}
	scope := c.skills.Scope(call.Config, call.Cwd)
	verb := ""
	if len(words) > 0 {
		verb, words = strings.ToLower(words[0].Text), words[1:]
	}
	given, err := slash.Parse("skills", verb, waitingUsage, slash.Options{}, call.Argument, words)
	if err != nil {
		return "", err
	}
	switch verb {
	case "", "pending":
		return listed(ctx, scope)
	case "approve", "apply":
		id, err := given.One("Give the change's id, or all.")
		if err != nil {
			return "", err
		}
		return approved(ctx, scope, id)
	case "reject", "deny", "drop":
		id, err := given.One("Give the change's id, or all.")
		if err != nil {
			return "", err
		}
		return refused(ctx, scope, id)
	case "diff":
		id, err := given.One("Give the change's id.")
		if err != nil {
			return "", err
		}
		return diffed(ctx, scope, id)
	case "approval", "mode":
		return approval(scope, given)
	}
	return "", slash.Wrong("skills", waitingUsage, fmt.Sprintf("/skills has no %s. ", strs.Typed(verb))+waitingGuide)
}

// Whether writes of skills ask first, as a line
func state(scope *skills.Scope) string {
	if scope.Config.GetBool(skillsconfig.WriteApproval) {
		return "Changes to skills ask for your approval first (skills.write_approval is on)."
	}
	return "Changes to skills are made without asking (skills.write_approval is off). Writes held before stay until you answer them."
}

// The writes held, oldest first, each with who asked, where, when and why it waits
func listed(ctx context.Context, scope *skills.Scope) (string, error) {
	writes, err := scope.Waiting(ctx, true)
	if err != nil {
		return "", err
	}
	lines := []string{state(scope), ""}
	if len(writes) == 0 {
		return strings.Join(append(lines, "No change to skills waits for your approval."), "\n"), nil
	}
	lines = append(lines, fmt.Sprintf("**%s waiting:**", strs.Count(len(writes), "change")))
	for _, w := range writes {
		where := ""
		if w.Source != "" {
			where = " in " + w.Source
		}
		lines = append(lines, fmt.Sprintf("- `%s` %s (%s%s, %s). %s", w.ID, w.Summary, origin(w.Origin), where, render.Relative(w.Created()),
			w.Reason))
	}
	return strings.Join(append(lines, "", "/skills diff <id> shows what one would change, /skills approve <id> makes it, /skills reject <id> "+
		"drops it."), "\n"), nil
}

// Who asked for a held write, as a user reads it
func origin(name string) string {
	switch name {
	case "background_review":
		return "a review"
	case "curator":
		return "the curator"
	}
	return "the agent"
}

// Approves the write of the id, or every write held in the order they were made
func approved(ctx context.Context, scope *skills.Scope, id string) (string, error) {
	if !strings.EqualFold(id, "all") {
		return scope.Allow(ctx, id)
	}
	writes, err := scope.Waiting(ctx, true)
	if err != nil {
		return "", err
	}
	if len(writes) == 0 {
		return "No change to skills waits for your approval.", nil
	}
	var said []string
	for _, w := range writes {
		text, err := scope.Allow(ctx, w.ID)
		switch {
		case errors.Is(err, skills.ErrNotWaiting):
			// Applied or refused already with a write before it to the same skill
		case err != nil:
			said = append(said, w.ID+": "+strs.Sentence(err.Error()))
		default:
			said = append(said, text)
		}
	}
	// Several results are a Markdown list, so the chat shows each on its own line
	if len(said) < 2 {
		return strings.Join(said, ""), nil
	}
	return "- " + strings.Join(said, "\n- "), nil
}

// Refuses the write of the id, or every write held
func refused(ctx context.Context, scope *skills.Scope, id string) (string, error) {
	if !strings.EqualFold(id, "all") {
		if err := scope.Refuse(ctx, id); err != nil {
			return "", err
		}
		return "Refused " + id + ". Nothing was written.", nil
	}
	writes, err := scope.Waiting(ctx, true)
	if err != nil {
		return "", err
	}
	n := 0
	for _, w := range writes {
		if scope.Refuse(ctx, w.ID) == nil {
			n++
		}
	}
	return "Refused " + strs.Count(n, "change") + " to skills. Nothing was written.", nil
}

// What the write of the id would change
func diffed(ctx context.Context, scope *skills.Scope, id string) (string, error) {
	writes, err := scope.Waiting(ctx, true)
	if err != nil {
		return "", err
	}
	for _, w := range writes {
		if w.ID == id {
			return fmt.Sprintf("**Change %s waiting:** %s\n\n```diff\n%s\n```", w.ID, w.Summary, strings.TrimRight(w.Diff, "\n")), nil
		}
	}
	return "", skills.ErrNotWaiting
}

// Turns the asking before writes of skills on or off, or says how it stands
func approval(scope *skills.Scope, given slash.Given) (string, error) {
	if len(given.Words) == 0 {
		return state(scope) + "\nSet it with /skills approval on or off.", nil
	}
	word, err := given.One("Say on or off.")
	if err != nil {
		return "", err
	}
	on, known := map[string]bool{"on": true, "true": true, "yes": true, "off": false, "false": false, "no": false}[strings.ToLower(word)]
	if !known {
		return "", given.Wrong("Say on or off.")
	}
	if err := scope.Config.Change(skillsconfig.WriteApproval, on); err != nil {
		return "", fmt.Errorf("Couldn't change whether skill changes need approval. %s", strs.Sentence(err.Error()))
	}
	return state(scope), nil
}
