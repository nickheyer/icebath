package server

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/projects"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// What the agent does as sessions move into projects and projects change: shows again the project each session it runs works in
type moves struct {
	agent *Agent
}

func (m moves) Hooks() projects.Hooks {
	return projects.Hooks{Changed: func(context.Context) { m.agent.republish() }}
}

// Publishes again the state of every session this server runs, which names the folder and the project it works in, to the windows
// watching it. In the background, so a session moved from inside its own turn, such as by the projects tool, never waits on it. A session
// nobody watches is read again by the next window that does, and nothing is published once the agent is closing
func (a *Agent) republish() {
	a.aside(func() {
		for _, r := range a.held() {
			if a.ctx.Err() != nil {
				return
			}
			r.mu.Lock()
			watched := len(r.watchers) > 0
			r.mu.Unlock()
			if watched {
				a.changed(r)
			}
		}
		a.stir()
	})
}

// Folder the session of the run works in and the title of the project that folder lies in, empty for none. Both empty while the session
// can't be read
func (a *Agent) located(r *run) (string, string) {
	store, err := a.store()
	if err != nil {
		return "", ""
	}
	session, err := store.Get(a.ctx, r.sessionID())
	if err != nil {
		return "", ""
	}
	return a.locatedIn(session)
}

// Folder the session the record is of works in and the title of the project that folder lies in, empty for none. Both empty for no record
func (a *Agent) locatedIn(session *sessionsv1.Session) (string, string) {
	if session == nil {
		return "", ""
	}
	folder := session.GetDirectory()
	if a.projects == nil {
		return folder, ""
	}
	project, ok := a.projects.Of(folder)
	if !ok {
		return folder, ""
	}
	return folder, project.Title()
}
