package sessions

import (
	"context"
	"database/sql"
)

// SetSent and SetLatestSent record the model-facing prompt text for a user row stored before prompt assembly (such as compacted or
// pre-turn writes) so reloads send identical bytes and preserve the provider's prompt cache (upstream api_content.py). Each write updates
// one active user row only if its text matches, increments the transcript revision via the trigger, and returns *sessions.Elsewhere if
// another live process owns the session.

func (s *store) SetSent(ctx context.Context, id string, message int64, text, sent string) (bool, error) {
	if id == "" || message <= 0 {
		return false, nil
	}
	return s.editRows(ctx, id, false, func(tx *sql.Tx) (int64, error) { return setSent(ctx, tx, id, message, text, sent) })
}

func (s *store) SetLatestSent(ctx context.Context, id, text, sent string) (bool, error) {
	if id == "" {
		return false, nil
	}
	return s.editRows(ctx, id, false, func(tx *sql.Tx) (int64, error) { return setLatestSent(ctx, tx, id, text, sent) })
}
