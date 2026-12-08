package app

import (
	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Sessions read to find the newest of a profile, the newest of them by when each last changed taken
const newestOf = 50

// Follows whether the app opens on the newest session of its profile rather than a new one
func (d *desk) followResume(_ *tui.Kit, value string) tea.Cmd {
	d.resumeLast = app.On(value)
	return nil
}

// Opens the newest session of the terminal's profile in a window as the app starts, read off the UI loop. Sessions belonging to another
// process or another terminal are never auto-opened; a new session starts instead so foreign sessions are viewed or cloned only by explicit
// user action.
func (d *desk) openNewest() tea.Cmd {
	ctx := d.kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		listed, err := d.sessions.List(ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{Limit: newestOf}})
		var newest *sessionsv1.Session
		if err == nil {
			for _, session := range listed.GetSessions() {
				if o := session.GetOwner(); o != nil && o.GetProcess() != "" && !o.GetHere() {
					continue
				}
				if o := session.GetOwner(); o != nil && o.GetHere() && o.GetPurpose() == "server" {
					continue
				}
				if newest == nil || session.GetUpdated().AsTime().After(newest.GetUpdated().AsTime()) {
					newest = session
				}
			}
		}
		return func() tea.Cmd {
			if newest == nil || d.runByOf(newest.GetId(), newest.GetOwner()) != "" {
				return d.kit.WM.OpenHere(d.start(nil, ""))
			}
			return d.show(newest)
		}
	})
}
