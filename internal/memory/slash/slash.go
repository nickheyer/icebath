package slash

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/memory"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// usage is the /memory argument syntax summary.
const usage = "[pending|approve <id|all>|reject <id|all>|approval on|off]"

// guide is the /memory help text shown to users.
const guide = "/memory lists pending changes to the agent's notes. Changes that need approval wait here when no one can approve them immediately, such as during scheduled jobs or reviews.\n" +
	"Use /memory approve <id> to apply a change or /memory reject <id> to discard it. Use all instead of an ID to handle every pending change.\n" +
	"/memory approval on or off enables or disables approval for changes to notes."

type commands struct {
	memory *memory.Memory
}

func Register(registry *slash.Slash, m *memory.Memory) {
	registry.Register(commands{memory: m})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "memory", Usage: usage, Help: "Review pending changes to the agent's notes",
		Run: c.pending}}
}

// pending handles the /memory slash command for reviewing and acting on staged note writes.
func (c commands) pending(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.answer(ctx, call))
}

func (c commands) answer(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return "", err
	}
	if len(words) > 0 && slash.Helping(words[0].Text) || slash.Asked(words, 0) {
		return guide, nil
	}
	if call.Config == nil {
		return "", errors.New("/memory needs a session.")
	}
	cfg := call.Config
	verb := ""
	if len(words) > 0 {
		verb, words = strings.ToLower(words[0].Text), words[1:]
	}
	given, err := slash.Parse("memory", verb, usage, slash.Options{}, call.Argument, words)
	if err != nil {
		return "", err
	}
	switch verb {
	case "", "pending":
		return listed(cfg)
	case "approve", "apply":
		id, err := given.One("Provide a change ID or 'all'.")
		if err != nil {
			return "", err
		}
		return c.approved(ctx, cfg, id)
	case "reject", "deny", "drop":
		id, err := given.One("Provide a change ID or 'all'.")
		if err != nil {
			return "", err
		}
		return c.refused(ctx, cfg, id)
	case "approval", "mode":
		return approval(cfg, given)
	}
	return "", slash.Wrong("memory", usage, fmt.Sprintf("Unknown /memory subcommand %s. ", strs.Typed(verb))+guide)
}

// state summarizes whether memory.write_approval is enabled.
func state(cfg *config.Config) string {
	if memoryconfig.Approval(cfg) {
		return "Note changes require approval first (memory.write_approval is on)."
	}
	return "Note changes apply without asking (memory.write_approval is off). Previously staged changes remain pending until resolved."
}

// origin returns the user-facing origin label for a staged write.
func origin(name string) string {
	if name == memory.OriginReview {
		return "a review"
	}
	return "the agent"
}

// listed formats pending writes oldest first with IDs, summaries, origins, and relative timestamps.
func listed(cfg *config.Config) (string, error) {
	queue := memory.PendingOf(cfg)
	writes, err := queue.List()
	if err != nil {
		return "", err
	}
	if err := queue.Look(); err != nil {
		log.Debug().Err(err).Msg("memory: failed to record pending approval view timestamp")
	}
	lines := []string{state(cfg), ""}
	if len(writes) == 0 {
		return strings.Join(append(lines, "No note changes are awaiting approval."), "\n"), nil
	}
	lines = append(lines, fmt.Sprintf("**%s pending:**", strs.Count(len(writes), "change")))
	for _, w := range writes {
		lines = append(lines, fmt.Sprintf("- `%s` %s (%s, %s)", w.ID, w.Summary(), origin(w.Origin), strs.Relative(w.Created)))
	}
	return strings.Join(append(lines, "", "/memory approve <id> applies a change, /memory reject <id> drops it."), "\n"), nil
}

// approved applies the staged change for id, or all staged changes in order.
// Changes that fail validation remain pending with an explanation.
func (c commands) approved(ctx context.Context, cfg *config.Config, id string) (string, error) {
	ids := []string{id}
	if strings.EqualFold(id, "all") {
		writes, err := memory.PendingOf(cfg).List()
		if err != nil {
			return "", err
		}
		if len(writes) == 0 {
			return "No note changes are awaiting approval.", nil
		}
		ids = ids[:0]
		for _, w := range writes {
			ids = append(ids, w.ID)
		}
	}
	var said []string
	for _, one := range ids {
		result, err := c.memory.Approve(ctx, cfg, one)
		switch {
		case errors.Is(err, memory.ErrOff):
			said = append(said, one+": writes to that file are disabled, so the change remains pending. Enable them first.")
		case err != nil && len(ids) == 1:
			return "", err
		case err != nil:
			said = append(said, one+": "+strs.Full(err.Error()))
		case !result.OK():
			said = append(said, one+": "+waits(result))
		default:
			said = append(said, "Applied "+one+".")
		}
	}
	return items(said), nil
}

// items returns a single line unchanged and joins several lines into a Markdown list, so the chat puts each on a separate line.
func items(lines []string) string {
	if len(lines) < 2 {
		return strings.Join(lines, "")
	}
	return "- " + strings.Join(lines, "\n- ")
}

// waits explains why a pending write could not be applied and remains queued.
func waits(result memory.Result) string {
	switch result.Problem {
	case memory.Full:
		return "Applying it would put the file at " + strs.Thousands(result.Used) + " of " + strs.Thousands(result.Limit) +
			" characters. Make room first, then approve it again."
	case memory.Flagged:
		return prompt.Refusal([]string{result.Detail}) + " Notes are injected into every prompt, so it remains pending."
	case memory.Unreadable:
		return "The file could not be read, so it remains pending. Verify it is readable plain text."
	}
	return "The entry has changed since this edit was proposed, so the edit is still pending. Drop it, or ask the agent again."
}

// refused discards the pending change for id, or all pending changes.
func (c commands) refused(ctx context.Context, cfg *config.Config, id string) (string, error) {
	if !strings.EqualFold(id, "all") {
		if err := c.memory.Reject(ctx, cfg, id); err != nil {
			return "", err
		}
		return "Dropped " + id + ". Nothing was written.", nil
	}
	writes, err := memory.PendingOf(cfg).List()
	if err != nil {
		return "", err
	}
	n := 0
	for _, w := range writes {
		if c.memory.Reject(ctx, cfg, w.ID) == nil {
			n++
		}
	}
	return "Dropped " + strs.Count(n, "change") + " to the agent's notes. Nothing was written.", nil
}

// approval turns approval for note changes on or off, or reports the current approval state
func approval(cfg *config.Config, given slash.Given) (string, error) {
	if len(given.Words) == 0 {
		return state(cfg) + "\nSet it with /memory approval on or off.", nil
	}
	word, err := given.One("Say on or off.")
	if err != nil {
		return "", err
	}
	on, known := map[string]bool{"on": true, "true": true, "yes": true, "off": false, "false": false, "no": false}[strings.ToLower(word)]
	if !known {
		return "", given.Wrong("Say on or off.")
	}
	if err := cfg.Change(memoryconfig.WriteApproval, on); err != nil {
		return "", fmt.Errorf("failed to update note approval setting: %s", strs.Sentence(err.Error()))
	}
	return state(cfg), nil
}
