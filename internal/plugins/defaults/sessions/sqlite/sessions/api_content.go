package sessions

import (
	"context"
	"database/sql"
)

// The text sent to the model for a user row that was stored before that text was put together, such as a row a compaction or an early
// write stored ahead of the turn, so a reload sends the same bytes and the provider's prompt cache holds (upstream api_content.py). Each
// write changes one row only while it is the active user row of the session and still holds the text the caller stored, so a row a
// compaction folded or another writer rewrote is left as it is. A change moves the transcript revision through the row trigger, and the
// write refuses with *sessions.Elsewhere while another live process runs the session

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
