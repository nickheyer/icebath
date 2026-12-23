package server

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Usage of /rewind and /image, as the agent's slash facet declares them.
const (
	rewindUsage = "[N [new text] | clone N]"
	imageUsage  = "<path> [pages]"
)

// promptsKept is how many of the newest messages a person sent /history lists and /rewind numbers.
const promptsKept = 500

// sentPrompts returns the messages a person sent in session id, oldest first, at most promptsKept of the newest: a user message that
// is neither kept from view nor an extension card.
func (a *Agent) sentPrompts(ctx context.Context, id string) ([]*sessionsv1.Message, error) {
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	messages, err := store.Messages(ctx, id, sessions.Display)
	if err != nil {
		return nil, err
	}
	var out []*sessionsv1.Message
	for _, message := range messages {
		if display := message.GetDisplay(); message.GetRole() == sessionsv1.Role_ROLE_USER && !message.GetRemoved() && display != "hidden" &&
			display != cardDisplay {
			out = append(out, message)
		}
	}
	return out[max(len(out)-promptsKept, 0):], nil
}

// History lists the messages the person sent in session id, numbered from the oldest as /rewind numbers them.
func (a *Agent) History(ctx context.Context, id string) (string, error) {
	prompts, err := a.sentPrompts(ctx, id)
	if err != nil {
		return "", err
	}
	if len(prompts) == 0 {
		return "You have not sent a message in this session yet.", nil
	}
	lines := []string{"Your messages in this session, oldest first. /rewind N takes one back with everything after it.", ""}
	for i, prompt := range prompts {
		text := strs.Fit(strs.Line(promptWords(prompt)), 100, "...")
		if len(prompt.GetMedia()) > 0 {
			text += " (" + strs.Count(len(prompt.GetMedia()), "image") + ")"
		}
		lines = append(lines, strconv.Itoa(i+1)+". "+text)
	}
	return strings.Join(lines, "\n"), nil
}

// promptWords returns the words of a prompt as the person wrote them: its shown text, which keeps collapsed pastes folded, or its text.
func promptWords(prompt *sessionsv1.Message) string {
	if shown := strings.TrimSpace(prompt.GetShown()); shown != "" {
		return shown
	}
	return prompt.GetText()
}

// Rewind handles /rewind. Alone it lists the messages. "N" says what message N holds and how to rewind it. "N new text" takes message
// N back with everything after it and sends the new text in its place. "clone N" starts a branch of the session before message N
// and returns the branch's session ID, which the caller's client opens. Numbers count the person's messages from the oldest, as
// /history lists them.
func (a *Agent) Rewind(ctx context.Context, id, argument string) (string, string, error) {
	argument = strings.TrimSpace(argument)
	if argument == "" {
		said, err := a.History(ctx, id)
		return said, "", err
	}
	usage := errors.New("Usage: /rewind " + rewindUsage + ". N counts your messages from the oldest, as /history lists them.")
	head, rest, _ := strings.Cut(argument, " ")
	clone := strings.EqualFold(head, "clone")
	if clone {
		head, rest, _ = strings.Cut(strings.TrimSpace(rest), " ")
		if strings.TrimSpace(rest) != "" {
			return "", "", usage
		}
	}
	n, err := strconv.Atoi(head)
	if err != nil {
		return "", "", usage
	}
	prompts, err := a.sentPrompts(ctx, id)
	if err != nil {
		return "", "", err
	}
	switch {
	case len(prompts) == 0:
		return "", "", errors.New("You have not sent a message in this session yet, so there is nothing to rewind.")
	case n < 1 || n > len(prompts):
		return "", "", fmt.Errorf("Pick a message from 1 to %d. /history lists them.", len(prompts))
	}
	prompt := prompts[n-1]
	if clone {
		return a.rewoundClone(ctx, id, n, prompt)
	}
	text := strings.TrimSpace(rest)
	if text == "" {
		return fmt.Sprintf("Your message %d is “%s”. Send /rewind %d followed by new text to take it back with everything after it "+
			"and send the new text in its place, or /rewind clone %d to try it again in a branch of this session.", n,
			strs.Fit(strs.Line(promptWords(prompt)), 200, "..."), n, n), "", nil
	}
	if len(prompt.GetMedia()) > 0 {
		return "", "", fmt.Errorf("Your message %d carries images, which text can't replace. Use /rewind clone %d to try it again in a "+
			"branch, or /undo to take back your last messages.", n, n)
	}
	removed, hint, err := a.edit(ctx, id, prompt.GetId(), text, false, "")
	if err != nil {
		return "", "", err
	}
	said := fmt.Sprintf("Took back your message %d and %s after it, and sent the new text in its place.", n, strs.Count(max(removed-1, 0),
		"message"))
	if hint.GetText() != "" {
		said += " " + hint.GetText()
	}
	return said, "", nil
}

// rewoundClone starts a branch of session id holding everything before the person's message n, and says how to send it there.
func (a *Agent) rewoundClone(ctx context.Context, id string, n int, prompt *sessionsv1.Message) (string, string, error) {
	service, err := a.sessionService()
	if err != nil {
		return "", "", err
	}
	session, _, err := a.stored(ctx, id)
	if err != nil {
		return "", "", err
	}
	branched, err := service.Branch(ctx, &sessionsv1.BranchRequest{Id: id, Before: prompt.GetId(), Profile: session.GetProfile()})
	if err != nil {
		return "", "", err
	}
	next := branched.GetSession()
	return fmt.Sprintf("Started the branch %s of this session, holding everything before your message %d. Send the message again there, "+
		"or anything else: “%s”", sessionNamed(next), n, strs.Fit(strs.Line(promptWords(prompt)), 200, "...")), next.GetId(), nil
}

// sessionNamed names a session by its title and ID, or its ID alone.
func sessionNamed(session *sessionsv1.Session) string {
	if title := strs.Line(session.GetTitle()); title != "" {
		return "“" + title + "” (" + session.GetId() + ")"
	}
	return session.GetId()
}

// DeleteSession deletes session id after the person confirms it, with whatever blocks the delete cleared first, and starts a new session
// in its place, as /new does, which the session's watchers are told about. It returns what it did and the new session's ID.
func (a *Agent) DeleteSession(ctx context.Context, id string) (string, string, error) {
	service, err := a.sessionService()
	if err != nil {
		return "", "", err
	}
	session, _, err := a.stored(ctx, id)
	if err != nil {
		return "", "", err
	}
	ok, note, err := a.Confirm(ctx, id, "delete", "the session "+sessionNamed(session)+" with its messages, continuations and subagents")
	if err != nil {
		return "", "", err
	}
	if !ok {
		return strs.Filled(note, "The session was not deleted."), "", nil
	}
	next, messages, err := a.Renew(ctx, id, "")
	if err != nil {
		return "", "", err
	}
	deleted, err := service.Delete(ctx, &sessionsv1.DeleteRequest{Id: id, Profile: session.GetProfile(), ClearBlockers: true})
	if err != nil {
		return "", next, fmt.Errorf("A new session took this one's place, but this one could not be deleted: %s", strs.Sentence(err.Error()))
	}
	said := "Deleted the session " + sessionNamed(session)
	if extra := len(deleted.GetIds()) - 1; extra > 0 {
		said += " and " + strs.Count(extra, "session") + " it continued into or started"
	}
	said += ". A new session took its place."
	if len(messages) > 0 {
		said += "\n\n" + strings.Join(messages, "\n")
	}
	return said, next, nil
}

// Image stages an image, the pages of a PDF, or any other file from the server's computer for the session's next message: /image <path>
// [pages], with the path as typed or dropped.
func (a *Agent) Image(ctx context.Context, id, argument string) (string, error) {
	argument = strings.TrimSpace(argument)
	if argument == "" {
		return "", errors.New("Usage: /image " + imageUsage + ". The path is a file on the computer icebath runs on.")
	}
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	path, pages := argument, ""
	if at := strings.LastIndex(argument, " "); at > 0 && pageRange(strings.TrimSpace(argument[at+1:])) {
		path, pages = strings.TrimSpace(argument[:at]), strings.TrimSpace(argument[at+1:])
	}
	staged, err := a.Attach(ctx, r, &agentv1.AttachRequest{SessionId: id, Path: path, Pages: pages})
	if err != nil {
		return "", err
	}
	said := "Staged " + strs.Count(len(staged.GetStaged()), "attachment") + " for your next message, " + strs.Count(int(staged.GetCount()),
		"attachment") + " in all."
	if staged.GetPages() > 0 {
		said += fmt.Sprintf(" Pages %d to %d of %d.", staged.GetFirstPage(), staged.GetLastPage(), staged.GetPages())
	}
	if note := strings.TrimSpace(staged.GetNote()); note != "" {
		said += " " + strs.Sentence(note)
	}
	return said, nil
}

// pageRange reports whether word is a PDF page range, such as "3" or "2-5".
func pageRange(word string) bool {
	first, last, ranged := strings.Cut(word, "-")
	if _, err := strconv.Atoi(first); err != nil {
		return false
	}
	if ranged {
		_, err := strconv.Atoi(last)
		return err == nil
	}
	return true
}
