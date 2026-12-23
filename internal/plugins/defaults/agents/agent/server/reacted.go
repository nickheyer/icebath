package server

import (
	"strings"

	"github.com/rs/zerolog/log"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// notesKept caps pending per-session turn notes.
const notesKept = 20

// Reaction author and max quoted message length for reaction notes.
const (
	reactionAuthor = "user"
	reactedQuote   = 120
)

// noteNext queues a one-shot note for the next turn in session.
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

// carryNotesLocked moves pending next-turn notes from previous to next after compaction. Caller locks a.mu.
func (a *Agent) carryNotesLocked(previous, next string) {
	if previous == "" || next == "" || previous == next {
		return
	}
	notes := a.nextNotes[previous]
	if len(notes) == 0 {
		return
	}
	delete(a.nextNotes, previous)
	merged := append(notes, a.nextNotes[next]...)
	if over := len(merged) - notesKept; over > 0 {
		merged = merged[over:]
	}
	a.nextNotes[next] = merged
}

// takeNotes returns and clears pending turn notes and unseen user reactions for session without mutating stored messages.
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

// reactionNotes fetches and formats unseen user reactions for session, marking them seen atomically.
func (a *Agent) reactionNotes(session string) string {
	store, err := a.store()
	if err != nil {
		return ""
	}
	pending, err := store.UnseenReactions(a.ctx, session, reactionAuthor)
	if err != nil {
		log.Warn().Str("session", session).Err(err).Msg("Failed to read unseen reactions for session")
		return ""
	}
	lines := make([]string, 0, len(pending))
	for _, reaction := range pending {
		whose := "your"
		if reaction.GetRole() == sessionsv1.Role_ROLE_USER {
			whose = "their own"
		}
		// Omit quote when the target message has no text (e.g., attachments or tool calls).
		if quote := strs.Clip(strs.Line(reaction.GetText()), reactedQuote); quote != "" {
			lines = append(lines, "[The user reacted "+reaction.GetEmoji()+" to "+whose+" message: \""+quote+"\"]")
		} else {
			lines = append(lines, "[The user reacted "+reaction.GetEmoji()+" to "+whose+" earlier message]")
		}
	}
	return strings.Join(lines, "\n")
}
