package sessions

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Unbound lists, in one read, the sessions of the user on the chat app in the profile that a topic can take up: the chat app of a row is
// its surface, else the source that made it, and a session a topic binding of the app names is left out, as is one a chat of the app talks
// to now, which a route of the app's own scope names, so every session another chat holds stays off the list wherever the chat runs. A
// session a summary ended is left out too, because the chat resumes at its tip. The newest trusted activity comes first, then the latest
// start. An app the schema keeps no topic tables for has no bound sessions. A limit of 0 lists none and a negative limit lists every such
// session, as SQLite reads a negative LIMIT.
func (s *store) Unbound(ctx context.Context, profile, source, user string, limit int) ([]*sessionsv1.Session, error) {
	if limit == 0 {
		return nil, nil
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, unboundSQL(source), profile, source, user, source, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []*sessionsv1.Session
	for rows.Next() {
		var raw string
		session, err := scan(rows, &raw)
		if err != nil {
			return nil, err
		}
		session.Preview = preview(raw)
		list = append(list, session)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.owners(list...)
	return list, nil
}

// unboundSQL returns the read of Unbound for the chat app. It binds the profile, the chat app, the user, the chat app again as the scope
// of its routes, and the limit, and reads the columns scan reads with the raw preview after them
func unboundSQL(source string) string {
	where := []string{`s.profile = ?`, surfaceOf("s") + ` = ?`, `s.user_id = ?`, `COALESCE(s.end_reason, '') <> '` + sessions.EndCompression + `'`,
		`NOT EXISTS (SELECT 1 FROM gateway_routing r WHERE json_extract(r.entry_json, '$.` + sessions.RouteSessionField + `') = s.id AND r.scope = ?)`}
	if _, bindings, ok := topicTableNames(source); ok {
		where = append(where, `NOT EXISTS (SELECT 1 FROM `+bindings+` b WHERE b.session_id = s.id)`)
	}
	return `SELECT ` + columns + `, ` + previewSQL("s") + ` FROM sessions s` + whereSQL(where) + ` ORDER BY ` + lastActive("s") +
		` DESC, s.started_at DESC, s.id DESC LIMIT ?`
}
