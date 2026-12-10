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
)

// waitingUsage lists supported /skills subcommands for chat autocomplete.
const waitingUsage = "[pending|approve <id|all>|reject <id|all>|diff <id>|approval on|off]"

// waitingGuide documents /skills subcommands for users.
const waitingGuide = "/skills manages skill edits queued for approval (for example, edits created during scheduled jobs or reviews).\n" +
	"/skills approve <id> applies a change (and any earlier changes to the same skill), /skills reject <id> discards it (use all for every pending change), " +
	"/skills diff <id> previews a change, and /skills approval on|off toggles write approval prompts."

// waiting handles the /skills slash command to inspect and act on pending skill edits.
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
		return "", errors.New("/skills requires an active session.")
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
		id, err := given.One("Specify a change ID or \"all\".")
		if err != nil {
			return "", err
		}
		return approved(ctx, scope, id)
	case "reject", "deny", "drop":
		id, err := given.One("Specify a change ID or \"all\".")
		if err != nil {
			return "", err
		}
		return refused(ctx, scope, id)
	case "diff":
		id, err := given.One("Specify a change ID.")
		if err != nil {
			return "", err
		}
		return diffed(ctx, scope, id)
	case "approval", "mode":
		return approval(scope, given)
	}
	return "", slash.Wrong("skills", waitingUsage, fmt.Sprintf("Unknown /skills subcommand %s. ", strs.Typed(verb))+waitingGuide)
}

// state reports whether skill writes currently require approval.
func state(scope *skills.Scope) string {
	if skillsconfig.Approval(scope.Config) {
		return "Skill changes require approval first (skills.write_approval is on)."
	}
	return "Skill changes apply immediately without asking (skills.write_approval is off). Previously pending changes remain until handled."
}

// listed formats all pending skill edits oldest first with origin, source, age, and reason.
func listed(ctx context.Context, scope *skills.Scope) (string, error) {
	writes, err := scope.Waiting(ctx, true)
	if err != nil {
		return "", err
	}
	lines := []string{state(scope), ""}
	if len(writes) == 0 {
		return strings.Join(append(lines, "No pending skill changes."), "\n"), nil
	}
	lines = append(lines, fmt.Sprintf("**%s pending:**", strs.Count(len(writes), "change")))
	for _, w := range writes {
		where := ""
		if w.Source != "" {
			where = " in " + w.Source
		}
		lines = append(lines, fmt.Sprintf("- `%s` %s (%s%s, %s). %s", w.ID, w.Summary, origin(w.Origin), where, strs.Relative(w.Created()),
			w.Reason))
	}
	return strings.Join(append(lines, "", "/skills diff <id> previews changes, /skills approve <id> applies one, /skills reject <id> "+
		"discards one."), "\n"), nil
}

// origin returns a readable label for the component that requested the skill change.
func origin(name string) string {
	switch name {
	case "background_review":
		return "background review"
	case "curator":
		return "curator"
	}
	return "agent"
}

// approved applies the pending edit identified by id, or all pending edits in creation order.
func approved(ctx context.Context, scope *skills.Scope, id string) (string, error) {
	if !strings.EqualFold(id, "all") {
		return scope.Allow(ctx, id)
	}
	writes, err := scope.Waiting(ctx, true)
	if err != nil {
		return "", err
	}
	if len(writes) == 0 {
		return "No pending skill changes.", nil
	}
	var said []string
	for _, w := range writes {
		text, err := scope.Allow(ctx, w.ID)
		switch {
		case errors.Is(err, skills.ErrNotWaiting):
			// Already applied or rejected alongside an earlier write to the same skill.
		case err != nil:
			said = append(said, w.ID+": "+strs.Sentence(err.Error()))
		default:
			said = append(said, text)
		}
	}
	// Format multiple outcomes in a Markdown list so each entry renders on its own line.
	if len(said) < 2 {
		return strings.Join(said, ""), nil
	}
	return "- " + strings.Join(said, "\n- "), nil
}

// refused rejects the pending edit identified by id, or all pending edits.
func refused(ctx context.Context, scope *skills.Scope, id string) (string, error) {
	if !strings.EqualFold(id, "all") {
		if err := scope.Refuse(ctx, id); err != nil {
			return "", err
		}
		return "Rejected " + id + ". No files were modified.", nil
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
	return "Rejected " + strs.Count(n, "change") + " to skills. No files were modified.", nil
}

// diffed returns the unified diff for the pending edit identified by id.
func diffed(ctx context.Context, scope *skills.Scope, id string) (string, error) {
	writes, err := scope.Waiting(ctx, true)
	if err != nil {
		return "", err
	}
	for _, w := range writes {
		if w.ID == id {
			return fmt.Sprintf("**Pending change %s:** %s\n\n```diff\n%s\n```", w.ID, w.Summary, strings.TrimRight(w.Diff, "\n")), nil
		}
	}
	return "", skills.ErrNotWaiting
}

// approval toggles write approval on or off, or displays the current state.
func approval(scope *skills.Scope, given slash.Given) (string, error) {
	if len(given.Words) == 0 {
		return state(scope) + "\nChange with /skills approval on or off.", nil
	}
	word, err := given.One("Specify \"on\" or \"off\".")
	if err != nil {
		return "", err
	}
	on, known := map[string]bool{"on": true, "true": true, "yes": true, "off": false, "false": false, "no": false}[strings.ToLower(word)]
	if !known {
		return "", given.Wrong("Specify \"on\" or \"off\".")
	}
	if err := scope.Config.Change(skillsconfig.WriteApproval, on); err != nil {
		return "", fmt.Errorf("Failed to update skill approval setting: %s", strs.Sentence(err.Error()))
	}
	return state(scope), nil
}
