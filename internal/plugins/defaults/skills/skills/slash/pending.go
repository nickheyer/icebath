package slash

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	"github.com/nickheyer/icebath/v2/internal/skills"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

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
		return skillsGuide, nil
	}
	if call.Config == nil {
		return "", errors.New("/skills requires an active session.")
	}
	scope := c.skills.Scope(call.Config, call.Cwd)
	verb := ""
	if len(words) > 0 {
		verb, words = strings.ToLower(words[0].Text), words[1:]
	}
	given, err := slash.Parse("skills", verb, skillsUsage, skillsOptions()[verb], call.Argument, words)
	if err != nil {
		return "", err
	}
	if said, handled, err := c.hubVerb(ctx, call, verb, given); handled {
		return said, err
	}
	// A chat app reads pending changes and their diffs, but only the person at this computer or a listed approver settles them.
	if settles(verb, given) && !trusted(ctx, call) {
		return "", fmt.Errorf("/skills %s changes what this profile's skills hold, so in a chat app only users listed under Approvers "+
			"in /settings approvals can run it. Run it in icebath on this computer, or ask an approver.", verb)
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
		target, err := given.One("Specify a pending change ID, or the name of a built-in skill to compare with the shipped copy.")
		if err != nil {
			return "", err
		}
		said, err := diffed(ctx, scope, target)
		if !errors.Is(err, skills.ErrNotWaiting) {
			return said, err
		}
		return bundledDiff(scope, target)
	case "approval", "mode":
		return approval(ctx, scope, given)
	}
	return "", slash.Wrong("skills", skillsUsage, fmt.Sprintf("Unknown /skills subcommand %s. Run /skills help for every subcommand.", strs.Typed(verb)))
}

// settles reports whether the /skills verb applies or drops a pending skill change, or switches the approval requirement.
func settles(verb string, given slash.Given) bool {
	switch verb {
	case "approve", "apply", "reject", "deny", "drop":
		return true
	case "approval", "mode":
		return len(given.Words) > 0
	}
	return false
}

// trusted reports whether the caller may settle pending skill changes: the person at this computer, or a chat sender the profile
// lists by ID as an approver. The approvers wildcard names nobody, so it admits no chat sender here.
func trusted(ctx context.Context, call *slash.Call) bool {
	if access.Local(call.Platform) {
		return true
	}
	author := tools.AuthorOf(ctx)
	if author.ID == "" || author.Bot {
		return false
	}
	return slices.ContainsFunc(call.Config.GetStringSlice(approvalsconfig.Approvers), func(id string) bool {
		return strings.TrimSpace(id) == author.ID
	})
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
func approval(ctx context.Context, scope *skills.Scope, given slash.Given) (string, error) {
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
	// Disabling write approval lets the agent edit profile skills unattended, so guarded senders are rejected (tools.GuardOf).
	// Re-enabling approval is always permitted.
	if why := tools.GuardOf(ctx); !on && why != "" {
		return "", errors.New(why)
	}
	if err := scope.Config.Change(skillsconfig.WriteApproval, on); err != nil {
		return "", fmt.Errorf("Failed to update skill approval setting: %s", strs.Sentence(err.Error()))
	}
	return state(scope), nil
}
