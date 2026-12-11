package server

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Unwell reports a session store that cannot be opened, is backing off after failed opens, or holds structural damage, so the server's
// readiness probe fails while conversations are not being saved. It reads only in-memory state and never opens the store.
func (s *service) Unwell(context.Context) []server.Problem {
	const name, title = "sessions", "Session store"
	store, err := s.store()
	if err != nil {
		return []server.Problem{{Name: name, Title: title, Why: strs.Full(err.Error())}}
	}
	if opener, ok := store.(sessions.Opener); ok {
		switch opening := opener.Opening(); opening.Status {
		case sessions.OpenUnavailable:
			return []server.Problem{{Name: name, Title: title, Why: strs.Full(opening.Reason) + " The next attempt to open it runs in " +
				strs.Span(max(time.Until(opening.Retry), time.Second).Round(time.Second)) + "."}}
		case sessions.OpenRetrying:
			return []server.Problem{{Name: name, Title: title, Why: strs.Full(opening.Reason) + " The next use of the store tries to open it again."}}
		}
	}
	if health, ok := store.(sessions.Health); ok && health.State() == sessions.StateCorrupt {
		return []server.Problem{{Name: name, Title: title, Why: "The session database has structural damage. Run Repair in /storage, " +
			"which makes a backup first."}}
	}
	return nil
}
