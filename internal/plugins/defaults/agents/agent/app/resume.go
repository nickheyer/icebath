package app

import (
	"slices"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// newestOf is the maximum number of sessions scanned when looking up the most recently updated session.
const newestOf = 50

// followResume updates whether the app opens the most recent profile session on startup.
func (d *desk) followResume(_ *tui.Kit, value string) tea.Cmd {
	d.resumeLast = app.On(value)
	return nil
}

// openNewest asynchronously opens the most recently updated interactive session available to this terminal, or opens a new session if none qualifies.
func (d *desk) openNewest() tea.Cmd {
	ctx := d.kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		listed, err := d.sessions.List(ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{Limit: newestOf}})
		var candidates []*sessionsv1.Session
		if err == nil {
			for _, session := range listed.GetSessions() {
				if session.GetSource() == sessions.SourceKanban {
					continue
				}
				if o := session.GetOwner(); o != nil && o.GetProcess() != "" && !o.GetHere() {
					continue
				}
				if o := session.GetOwner(); o != nil && o.GetHere() && o.GetPurpose() == "server" {
					continue
				}
				candidates = append(candidates, session)
			}
			slices.SortStableFunc(candidates, func(a, b *sessionsv1.Session) int {
				return -compareTime(activity(a), activity(b))
			})
		}
		return func() tea.Cmd {
			for _, session := range candidates {
				id := session.GetId()
				said, _ := d.sessionRunBy(id, session.GetSource(), session.GetOwner())
				if d.heldElsewhere(id) || said != "" {
					continue
				}
				return d.show(session)
			}
			return d.kit.WM.OpenHere(d.start(nil, ""))
		}
	})
}
