package slash

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/slash"
)

// Subcommands of /goal that manage the active goal rather than setting a new one.
var (
	goalResumeWords = []string{"resume", "continue", "unpause"}
	goalClearWords  = []string{"clear", "stop", "done"}
	goalControl     = []string{"status", "show", "pause", "resume", "continue", "unpause", "unwait"}
)

// Handles /goal: sets a standing goal or runs a goal control subcommand (requiring -- before control keywords used as goal text).
func (c commands) goal(ctx context.Context, call *slash.Call) (string, error) {
	argument := strings.TrimSpace(call.Argument)
	head, rest, _ := strings.Cut(argument, " ")
	verb, rest := strings.ToLower(head), strings.TrimSpace(rest)
	switch {
	case verb == "--":
		return c.setGoal(ctx, call.SessionID, rest, false)
	case verb == "wait":
		return c.waitGoal(ctx, call.SessionID, rest)
	case verb == "gate":
		return c.gate(ctx, call.SessionID, rest)
	case verb == "draft":
		if rest == "" {
			return "", errors.New("Usage: /goal draft <what the agent should achieve, in plain language>")
		}
		return c.setGoal(ctx, call.SessionID, rest, true)
	case slices.Contains(goalClearWords, verb) && rest == "":
		return c.agent.ClearGoal(ctx, call.SessionID)
	case slices.Contains(goalClearWords, verb):
		// Clear subcommands only run without trailing arguments.
		return "No change. /goal " + verb + " clears the goal only when passed without arguments. Prefix with /goal -- to set a goal starting with that word.", nil
	case verb == "" || slices.Contains(goalControl, verb):
		note, err := c.control(ctx, call.SessionID, verb)
		if err != nil || rest == "" {
			return note, err
		}
		return note + "\n\nRan /goal " + verb + " only. Prefix with /goal -- to set a goal starting with that word.", nil
	}
	return c.setGoal(ctx, call.SessionID, argument, false)
}

// Dispatches a /goal control subcommand.
func (c commands) control(ctx context.Context, id, verb string) (string, error) {
	var note string
	var err error
	switch {
	case verb == "" || verb == "status":
		return c.agent.GoalStatus(ctx, id)
	case verb == "show":
		return c.agent.ShowGoal(ctx, id)
	case verb == "pause":
		note, _, err = c.agent.PauseGoal(ctx, id)
	case slices.Contains(goalResumeWords, verb):
		note, _, err = c.agent.ResumeGoal(ctx, id)
	default:
		note, _, err = c.agent.UnwaitGoal(ctx, id)
	}
	return note, err
}

func (c commands) setGoal(ctx context.Context, id, text string, draft bool) (string, error) {
	note, _, err := c.agent.SetGoal(ctx, id, text, draft, false)
	return note, err
}

// Handles /goal wait: parks the goal until the specified PID exits.
func (c commands) waitGoal(ctx context.Context, id, argument string) (string, error) {
	word, reason, _ := strings.Cut(argument, " ")
	if word == "" {
		return "", errors.New("Usage: /goal wait <pid> [reason]")
	}
	pid, err := strconv.Atoi(word)
	if err != nil || pid <= 0 {
		return "", errors.New("The process ID after /goal wait must be a positive integer (e.g., /goal wait 4182).")
	}
	return c.agent.WaitGoal(ctx, id, pid, strings.TrimSpace(reason))
}

// Handles /goal gate: manages verification commands required before the goal completes.
func (c commands) gate(ctx context.Context, id, argument string) (string, error) {
	head, rest, _ := strings.Cut(argument, " ")
	verb, rest := strings.ToLower(head), strings.TrimSpace(rest)
	var note string
	var err error
	switch {
	case verb == "" || verb == "list":
		return c.agent.Gates(ctx, id)
	case verb == "add" && rest != "":
		note, _, err = c.agent.AddGate(ctx, id, rest)
	case (verb == "rm" || verb == "remove") && rest != "":
		n, convErr := strconv.Atoi(rest)
		if convErr != nil {
			return "", errors.New("Gate number must be an integer (e.g., /goal gate rm 1).")
		}
		note, _, err = c.agent.RemoveGate(ctx, id, n)
	case verb == "clear" && rest == "":
		note, _, err = c.agent.ClearGates(ctx, id)
	default:
		return "", errors.New("Usage: /goal gate " + gateUsage)
	}
	return note, err
}

// Handles /subgoal: lists, adds, removes, or clears subgoal criteria.
func (c commands) subgoal(ctx context.Context, call *slash.Call) (string, error) {
	argument := strings.TrimSpace(call.Argument)
	head, rest, _ := strings.Cut(argument, " ")
	verb, rest := strings.ToLower(head), strings.TrimSpace(rest)
	var note string
	var err error
	switch {
	case argument == "":
		return c.agent.Subgoals(ctx, call.SessionID)
	case (verb == "remove" || verb == "rm") && numbered(rest):
		note, _, err = c.agent.RemoveSubgoal(ctx, call.SessionID, place(rest))
	case verb == "clear" && rest == "":
		note, _, err = c.agent.ClearSubgoals(ctx, call.SessionID)
	default:
		note, _, err = c.agent.AddSubgoal(ctx, call.SessionID, argument)
	}
	return note, err
}

// Reports whether word consists solely of ASCII digits.
func numbered(word string) bool {
	word = strings.TrimSpace(word)
	return word != "" && strings.Trim(word, "0123456789") == ""
}

// Converts word to a 1-based list index, or returns 0 when invalid.
func place(word string) int {
	if !numbered(word) {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(word))
	return n
}
