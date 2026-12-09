package app

import (
	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Number of sessions read when looking for the newest profile session. The session with the latest change time wins
const newestOf = 50

// Follows whether the app opens on the newest profile session rather than a new session
func (d *desk) followResume(_ *tui.Kit, value string) tea.Cmd {
	d.resumeLast = app.On(value)
	return nil
}

// Opens the newest session in the terminal's profile in a window when the app starts, and reads the session list off the UI loop. It never
// opens a session that another process, another terminal or this process's server runs. A new session starts instead, so the user opens or
// clones such sessions only by explicit action.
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
