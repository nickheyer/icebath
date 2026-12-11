package server

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/projects"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// moves triggers session state updates when project definitions change.
type moves struct {
	agent *Agent
}

func (m moves) Hooks() projects.Hooks {
	return projects.Hooks{Changed: func(context.Context) {
		m.agent.republish()
		// Projects are shared by every profile, so the signal names none.
		m.agent.raise(hooks.Change{Topic: hooks.ChangedProjects})
	}}
}

// republish asynchronously refreshes session state for all watched local runs.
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

// located returns the session's working directory and project title.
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

// locatedIn returns session's working directory and project title.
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
