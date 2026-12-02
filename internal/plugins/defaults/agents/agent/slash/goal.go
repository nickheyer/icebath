package slash

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/slash"
)

// Words of /goal that control the goal rather than set one
var (
	goalResumeWords = []string{"resume", "continue", "unpause"}
	goalClearWords  = []string{"clear", "stop", "done"}
	goalControl     = []string{"status", "show", "pause", "resume", "continue", "unpause", "unwait"}
)

// /goal: sets a standing goal the agent works toward turn after turn, or shows, pauses, resumes, clears, gates or parks it. A control word
// with words after it runs alone and says so, since a control word never starts a goal unless -- goes before it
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
			return "", errors.New("Usage: /goal draft <what the agent should achieve, in plain words>")
		}
		return c.setGoal(ctx, call.SessionID, rest, true)
	case slices.Contains(goalClearWords, verb) && rest == "":
		return c.agent.ClearGoal(ctx, call.SessionID)
	case slices.Contains(goalClearWords, verb):
		// Clearing takes the word alone, so words after it neither clear the goal nor set one
		return "Nothing changed. /goal " + verb + " clears the goal when you type it alone. To set a goal that starts with that word, type " +
			"/goal -- before it.", nil
	case verb == "" || slices.Contains(goalControl, verb):
		note, err := c.control(ctx, call.SessionID, verb)
		if err != nil || rest == "" {
			return note, err
		}
		return note + "\n\nOnly /goal " + verb + " ran. To set a goal that starts with that word, type /goal -- before it.", nil
	}
	return c.setGoal(ctx, call.SessionID, argument, false)
}

// Runs a control word of /goal on the session's goal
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

// /goal wait: parks the goal until the process of the pid exits
func (c commands) waitGoal(ctx context.Context, id, argument string) (string, error) {
	word, reason, _ := strings.Cut(argument, " ")
	if word == "" {
		return "", errors.New("Usage: /goal wait <pid> [reason]")
	}
	pid, err := strconv.Atoi(word)
	if err != nil || pid <= 0 {
		return "", errors.New("The process ID after /goal wait must be a whole number, such as /goal wait 4182.")
	}
	return c.agent.WaitGoal(ctx, id, pid, strings.TrimSpace(reason))
}

// /goal gate: lists, adds, removes or clears the commands that must pass before the goal counts as done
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
			return "", errors.New("The gate number must be a whole number, such as /goal gate rm 1.")
		}
		note, _, err = c.agent.RemoveGate(ctx, id, n)
	case verb == "clear" && rest == "":
		note, _, err = c.agent.ClearGates(ctx, id)
	default:
		return "", errors.New("Usage: /goal gate " + gateUsage)
	}
	return note, err
}

// /subgoal: adds a criterion the goal must also meet, removes one or clears them; alone it lists them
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

// Whether the word is a place in a list as a person types it, a whole number of digits alone
func numbered(word string) bool {
	word = strings.TrimSpace(word)
	return word != "" && strings.Trim(word, "0123456789") == ""
}

// The place in a list the word gives, counting from 1, 0 for a word that is no place
func place(word string) int {
	if !numbered(word) {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(word))
	return n
}
