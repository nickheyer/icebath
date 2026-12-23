package sessions

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Unbound returns sessions belonging to user on source within profile that are eligible to bind to a topic (excluding sessions bound to a
// topic, active gateway routes for source, and compression-ended segments), ordered by most recent activity. A limit of 0 returns nil; a
// negative limit returns all matching sessions.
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

// unboundSQL builds the Unbound query for source. Parameter order: profile, surface/source, user_id, route scope, limit.
func unboundSQL(source string) string {
	where := []string{`s.profile = ?`, surfaceOf("s") + ` = ?`, `s.user_id = ?`, `COALESCE(s.end_reason, '') <> '` + sessions.EndCompression + `'`,
		`NOT EXISTS (SELECT 1 FROM gateway_routing r WHERE json_extract(r.entry_json, '$.` + sessions.RouteSessionField + `') = s.id AND r.scope = ?)`}
	if _, bindings, ok := topicTableNames(source); ok {
		where = append(where, `NOT EXISTS (SELECT 1 FROM `+bindings+` b WHERE b.session_id = s.id)`)
	}
	return `SELECT ` + columns + `, ` + previewSQL("s") + ` FROM sessions s` + whereSQL(where) + ` ORDER BY ` + lastActive("s") +
		` DESC, s.started_at DESC, s.id DESC LIMIT ?`
}
