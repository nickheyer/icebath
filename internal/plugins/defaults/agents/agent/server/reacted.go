package server

import "strings"

// Most notes kept for the next reply of one session, the oldest let go past it
const notesKept = 20

// Keeps a note the agent is told with the next reply of the session, which starts none, such as a reaction a person put on a reply in a
// chat app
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

// The notes kept for the next reply of the session, each told once, as one text. Empty for none
func (a *Agent) takeNotes(session string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	notes := a.nextNotes[session]
	delete(a.nextNotes, session)
	return strings.Join(notes, "\n")
}
