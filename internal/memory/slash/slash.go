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

// usage is the /memory argument summary in a chat app
const usage = "[pending|approve <id|all>|reject <id|all>|approval on|off]"

// guide is the /memory help text for a user who asks what the command takes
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
	return []slash.Command{{Name: "memory", Usage: usage, Help: "Review the changes to the agent's notes that wait for your approval",
		Run: c.pending}}
}

// /memory in a chat app: the changes to the notes held for approval, and their answers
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
		id, err := given.One("Give a change id, or all.")
		if err != nil {
			return "", err
		}
		return c.approved(ctx, cfg, id)
	case "reject", "deny", "drop":
		id, err := given.One("Give a change id, or all.")
		if err != nil {
			return "", err
		}
		return c.refused(ctx, cfg, id)
	case "approval", "mode":
		return approval(cfg, given)
	}
	return "", slash.Wrong("memory", usage, fmt.Sprintf("/memory has no %s. ", strs.Typed(verb))+guide)
}

// Whether changes to the notes ask first, as a line
func state(cfg *config.Config) string {
	if memoryconfig.Approval(cfg) {
		return "Changes to the agent's notes ask for your approval first (memory.write_approval is on)."
	}
	return "Changes to the agent's notes are made without asking (memory.write_approval is off). Changes held before stay until you " +
		"answer them."
}

// origin returns who asked for a held change, in words for the user
func origin(name string) string {
	if name == memory.OriginReview {
		return "a review"
	}
	return "the agent"
}

// The changes held, oldest first, each with its id, what it does, who asked and when
func listed(cfg *config.Config) (string, error) {
	queue := memory.PendingOf(cfg)
	writes, err := queue.List()
	if err != nil {
		return "", err
	}
	if err := queue.Look(); err != nil {
		log.Debug().Err(err).Msg("memory: a look at the writes held for approval was not noted")
	}
	lines := []string{state(cfg), ""}
	if len(writes) == 0 {
		return strings.Join(append(lines, "No change to the agent's notes waits for your approval."), "\n"), nil
	}
	lines = append(lines, fmt.Sprintf("**%s waiting:**", strs.Count(len(writes), "change")))
	for _, w := range writes {
		lines = append(lines, fmt.Sprintf("- `%s` %s (%s, %s)", w.ID, w.Summary(), origin(w.Origin), strs.Relative(w.Created)))
	}
	return strings.Join(append(lines, "", "/memory approve <id> applies a change, /memory reject <id> drops it."), "\n"), nil
}

// approved applies the change with the given id, or every held change in creation order. A change that cannot be applied still waits,
// and the answer gives the reason
func (c commands) approved(ctx context.Context, cfg *config.Config, id string) (string, error) {
	ids := []string{id}
	if strings.EqualFold(id, "all") {
		writes, err := memory.PendingOf(cfg).List()
		if err != nil {
			return "", err
		}
		if len(writes) == 0 {
			return "No change to the agent's notes waits for your approval.", nil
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
			said = append(said, one+": writes to that file are off, so the change still waits. Turn them on first.")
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

// waits explains to the user why a change could not be applied and still waits
func waits(result memory.Result) string {
	switch result.Problem {
	case memory.Full:
		return "Applying it would put the file at " + strs.Thousands(result.Used) + " of " + strs.Thousands(result.Limit) +
			" characters. Make room first, then approve it again."
	case memory.Flagged:
		return prompt.Refusal([]string{result.Detail}) + " The notes go into every prompt, so it still waits."
	case memory.Unreadable:
		return "The file could not be read, so it still waits. Check that it is plain text icebath may read."
	}
	return "The entry has changed since this edit was proposed, so the edit is still pending. Drop it, or ask the agent again."
}

// refused drops the change with the given id, or every held change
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
		return "", fmt.Errorf("The note approval setting was not changed. The error was: %s", strs.Sentence(err.Error()))
	}
	return state(cfg), nil
}
