package server

import (
	"strings"

	"github.com/rs/zerolog/log"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most notes kept for the next reply of one session, the oldest let go past it
const notesKept = 20

// The author the store keeps a person's reactions under, and the characters of a reacted message's text that the note about a reaction
// quotes
const (
	reactionAuthor = "user"
	reactedQuote   = 120
)

// Keeps a note the agent is told with the next reply of the session, which starts none, such as the switch to another model
func (a *Agent) noteNext(session, text string) {
	if text = strings.TrimSpace(text); session == "" || text == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.nextNotes == nil {
		a.nextNotes = map[string][]string{}
	}
	notes := append(a.nextNotes[session], text)
	if over := len(notes) - notesKept; over > 0 {
		notes = notes[over:]
	}
	a.nextNotes[session] = notes
}

// The notes for the next reply of the session, each told once, as one text: the notes kept for it, then the reactions a person put on the
// messages of the session since they were last told, which the store marks seen as it reads them. A reaction is told with the next user
// turn and never by changing the message it is on, so the transcript the model has read stays as it was. Empty for none
func (a *Agent) takeNotes(session string) string {
	a.mu.Lock()
	notes := a.nextNotes[session]
	delete(a.nextNotes, session)
	a.mu.Unlock()
	if told := a.reactionNotes(session); told != "" {
		notes = append(notes, told)
	}
	return strings.Join(notes, "\n")
}

// The reactions a person put on the messages of the session and its earlier segments that the agent was not told yet, one note on a line
// for each, quoting the start of the message it is on. The store reads them in the order of their messages and marks them seen in the
// same write, so each reaction is told once, in this process or in any other. Empty for none, and when the store can't be read
func (a *Agent) reactionNotes(session string) string {
	store, err := a.store()
	if err != nil {
		return ""
	}
	pending, err := store.UnseenReactions(a.ctx, session, reactionAuthor)
	if err != nil {
		log.Warn().Str("session", session).Err(err).Msg("Could not read the reactions to tell the agent")
		return ""
	}
	lines := make([]string, 0, len(pending))
	for _, reaction := range pending {
		whose := "your"
		if reaction.GetRole() == sessionsv1.Role_ROLE_USER {
			whose = "their own"
		}
		// A message with no text, such as one with only tool calls or an attachment, is named without a quote
		if quote := strs.Clip(strs.Line(reaction.GetText()), reactedQuote); quote != "" {
			lines = append(lines, "[The user reacted "+reaction.GetEmoji()+" to "+whose+" message: \""+quote+"\"]")
		} else {
			lines = append(lines, "[The user reacted "+reaction.GetEmoji()+" to "+whose+" earlier message]")
		}
	}
	return strings.Join(lines, "\n")
}
