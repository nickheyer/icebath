package slash

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/slash"
)

// Subcommands of /goal that manage the active goal rather than setting a new one.
var (
	goalResumeWords = []string{"resume", "continue", "unpause"}
	goalClearWords  = []string{"clear", "stop", "done"}
	goalControl     = []string{"status", "show", "pause", "resume", "continue", "unpause", "unwait", "subgoals"}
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
		return c.gate(ctx, call, rest)
	case verb == "add":
		if rest == "" {
			return "", errors.New("Usage: /goal add <criterion>. Use /goal -- <text> for a goal that starts with “add”.")
		}
		note, _, err := c.agent.AddSubgoal(ctx, call.SessionID, rest)
		return note, err
	case verb == "remove":
		var note string
		var err error
		switch {
		case strings.EqualFold(rest, "all"):
			note, _, err = c.agent.ClearSubgoals(ctx, call.SessionID)
		case numbered(rest):
			note, _, err = c.agent.RemoveSubgoal(ctx, call.SessionID, place(rest))
		default:
			return "", errors.New("Usage: /goal remove <N|all>, where N is the number /goal subgoals shows. Use /goal -- <text> for a goal " +
				"that starts with “remove”.")
		}
		return note, err
	case verb == "draft":
		if rest == "" {
			return "", errors.New("Usage: /goal draft <what the agent should achieve, in plain language>")
		}
		return c.setGoal(ctx, call.SessionID, rest, true)
	case slices.Contains(goalClearWords, verb) && rest == "":
		// A clear word ends the goal only alone: with words after it, it starts the text of a new goal (such as /goal stop the nightly
		// job), since guessing it meant clear would end a goal the user meant to keep.
		return c.agent.ClearGoal(ctx, call.SessionID)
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
	case verb == "subgoals":
		return c.agent.Subgoals(ctx, id)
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

// Handles /goal gate: manages verification commands required before the goal completes. A gate runs a shell command, so a chat
// sender whose commands are limited cannot add one: only a command admin, or the person at a local session, can.
func (c commands) gate(ctx context.Context, call *slash.Call, argument string) (string, error) {
	id := call.SessionID
	head, rest, _ := strings.Cut(argument, " ")
	verb, rest := strings.ToLower(head), strings.TrimSpace(rest)
	var note string
	var err error
	switch {
	case verb == "" || verb == "list":
		return c.agent.Gates(ctx, id)
	case verb == "add" && rest != "" && call.Commands != nil:
		return "", errors.New("Only command admins can add a goal gate here, because a gate runs a shell command.")
	case verb == "add" && rest != "":
		command, freeze, freezeErr := FrozenPaths(rest)
		if freezeErr != nil {
			return "", freezeErr
		}
		note, _, err = c.agent.AddGate(ctx, id, command, freeze)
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
	case verb == "--":
		if rest == "" {
			return "", errors.New("Usage: /subgoal -- <criterion>")
		}
		note, _, err = c.agent.AddSubgoal(ctx, call.SessionID, rest)
	case verb == "remove" || verb == "rm":
		if !numbered(rest) || place(rest) <= 0 {
			return "", errors.New("Usage: /subgoal remove <N>. Use /subgoal -- <text> for a criterion that starts with “" + verb + "”.")
		}
		note, _, err = c.agent.RemoveSubgoal(ctx, call.SessionID, place(rest))
	case verb == "clear":
		if rest != "" {
			return "", errors.New("Usage: /subgoal clear. Use /subgoal -- <text> for a criterion that starts with “clear”.")
		}
		note, _, err = c.agent.ClearSubgoals(ctx, call.SessionID)
	case verb == "add":
		if rest == "" {
			return "", errors.New("Usage: /subgoal add <criterion>")
		}
		note, _, err = c.agent.AddSubgoal(ctx, call.SessionID, rest)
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
