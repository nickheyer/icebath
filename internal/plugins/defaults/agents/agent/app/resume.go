package app

import (
	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Sessions read to find the newest of a profile, the newest of them by when each last changed taken
const newestOf = 50

// Follows whether the app opens on the newest session of its profile rather than a new chat
func (d *desk) followResume(_ *tui.Kit, value string) tea.Cmd {
	d.resumeLast = app.On(value)
	return nil
}

// Shows the newest session of the chat's profile in the chat the app started with, read off the UI loop: as it comes, unless a session
// was made meanwhile or the person began to type
func (c *chat) resumeNewest() tea.Cmd {
	service, profile := c.desk.sessions, c.on()
	return tui.Async(func() func() tea.Cmd {
		listed, err := service.List(c.kit.Env.Ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{Limit: newestOf, Profile: profile}})
		if err != nil {
			return nil
		}
		var newest *sessionsv1.Session
		for _, session := range listed.GetSessions() {
			if newest == nil || session.GetUpdated().AsTime().After(newest.GetUpdated().AsTime()) {
				newest = session
			}
		}
		if newest == nil {
			return nil
		}
		return func() tea.Cmd {
			if c.id != "" || !c.composer.Empty() {
				return nil
			}
			return c.switchTo(newest)
		}
	})
}
