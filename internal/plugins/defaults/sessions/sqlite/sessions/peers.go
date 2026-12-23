package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// peerStamped updates chat identity columns on a session row (surface, session_key, user_id, chat_id, chat_type, thread_id,`
// storing empty strings as NULL) and sets display_name, origin, and transport_profile when non-empty.
const peerStamped = `UPDATE sessions SET surface = ?, session_key = ?, user_id = NULLIF(?, ''), chat_id = NULLIF(?, ''),
	chat_type = NULLIF(?, ''), thread_id = NULLIF(?, ''), display_name = COALESCE(NULLIF(?, ''), display_name),
	origin_json = COALESCE(NULLIF(?, ''), origin_json), transport_profile = COALESCE(NULLIF(?, ''), transport_profile)`

// peerInserted inserts a missing session row with chat peer identity, setting surface as source and this process as creator,
// or fills empty identity columns if the row already exists.
const peerInserted = `INSERT INTO sessions (id, profile, source, surface, created_by, conversation_id, session_key, user_id, chat_id, chat_type,
	thread_id, display_name, origin_json, transport_profile, started_at) VALUES (?1, ?2, ?3, ?3, ?4, ?1, ?5, NULLIF(?6, ''), NULLIF(?7, ''),
	NULLIF(?8, ''), NULLIF(?9, ''), NULLIF(?10, ''), NULLIF(?11, ''), NULLIF(?12, ''), ?13)
	ON CONFLICT(id) DO UPDATE SET session_key = COALESCE(sessions.session_key, excluded.session_key),
		chat_id = COALESCE(sessions.chat_id, excluded.chat_id), chat_type = COALESCE(sessions.chat_type, excluded.chat_type),
		thread_id = COALESCE(sessions.thread_id, excluded.thread_id), display_name = COALESCE(sessions.display_name, excluded.display_name),
		origin_json = COALESCE(sessions.origin_json, excluded.origin_json),
		transport_profile = COALESCE(sessions.transport_profile, excluded.transport_profile)`

// StampPeer updates chat identity on a session in a single write (normalizing surface via surfaceName).
// Without stamp.Ancestors, missing rows insert into stamp.Profile (defaulting to DefaultProfile). With stamp.Ancestors,
// compression ancestors update without inserting; with stamp.Messaging, affected conversation receipts migrate to the messaging lane.
func (r routing) StampPeer(ctx context.Context, id, surface string, peer *sessionsv1.Peer, stamp sessions.PeerStamp) error {
	key := peer.GetSessionKey()
	if id == "" || key == "" {
		return nil
	}
	surface = surfaceName(surface)
	identity := []any{surface, key, peer.GetUserId(), peer.GetChatId(), peer.GetChatType(), peer.GetThreadId(), peer.GetDisplayName(),
		peer.GetOrigin(), stamp.TransportProfile}
	var touched []string
	err := r.s.write(ctx, func(tx *sql.Tx) error {
		touched = nil
		if stamp.Ancestors {
			if _, err := tx.ExecContext(ctx, compressionAncestry()+` `+peerStamped+` WHERE id IN (SELECT id FROM compression_lineage)`,
				append([]any{id}, identity...)...); err != nil {
				return err
			}
			rows, err := tx.QueryContext(ctx, compressionAncestry()+` SELECT lineage.id FROM compression_lineage lineage
				JOIN sessions s ON s.id = lineage.id`, id)
			if err != nil {
				return err
			}
			stamped, err := collect(rows)
			if err != nil {
				return err
			}
			touched = stamped
			if !stamp.Messaging || len(stamped) == 0 {
				return nil
			}
			moved, err := movedReceipts(ctx, tx, stamped)
			if err != nil {
				return err
			}
			_, handed, err := handOff(ctx, tx, moved)
			touched = slices.Compact(slices.Sorted(slices.Values(append(touched, handed...))))
			return err
		}
		changed, err := rowsChanged(ctx, tx, peerStamped+` WHERE id = ?`, append(identity, id)...)
		if err != nil {
			return err
		}
		touched = []string{id}
		if changed > 0 {
			return nil
		}
		_, err = tx.ExecContext(ctx, peerInserted, id, cmp.Or(stamp.Profile, profile.Default), surface, r.s.self(), key, peer.GetUserId(),
			peer.GetChatId(), peer.GetChatType(), peer.GetThreadId(), peer.GetDisplayName(), peer.GetOrigin(), stamp.TransportProfile, now())
		return err
	})
	if err != nil {
		return err
	}
	if len(touched) > 0 {
		r.s.changed(touched...)
	}
	return nil
}

// LatestPeer returns the most recent open, recoverable, or handed-off session matching peer by session_key (peerByKey),
// falling back to a session with messages matching (user, chat, chat_type, thread) via peerByTuple when chat and chat_type are set.
func (r routing) LatestPeer(ctx context.Context, profile, surface string, peer *sessionsv1.Peer) (*sessions.RecoveredPeer, error) {
	key := peer.GetSessionKey()
	if key == "" {
		return nil, nil
	}
	db, done, err := r.s.read(ctx)
	if err != nil {
		return nil, err
	}
	session, messages, err := latestPeer(ctx, db, profile, surfaceName(surface), key, peer)
	done()
	if err != nil || session == nil {
		return nil, err
	}
	r.s.owners(session)
	return &sessions.RecoveredPeer{Session: session, Messages: messages}, nil
}

// latestPeer queries LatestPeer candidates along with auxiliary usage and message presence.
func latestPeer(ctx context.Context, q querier, profile, surface, key string, peer *sessionsv1.Peer) (*sessionsv1.Session, bool, error) {
	var messages bool
	session, err := scan(q.QueryRowContext(ctx, peerByKey(), profile, key, surface), &messages)
	if errors.Is(err, sql.ErrNoRows) {
		if peer.GetChatId() == "" || peer.GetChatType() == "" {
			return nil, false, nil
		}
		session, err = scan(q.QueryRowContext(ctx, peerByTuple(), profile, surface, peer.GetUserId(), peer.GetChatId(), peer.GetChatType(),
			peer.GetThreadId()), &messages)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
	}
	if err != nil {
		return nil, false, err
	}
	if session.Helpers, err = helpers(ctx, q, session.GetId()); err != nil {
		return nil, false, err
	}
	return session, messages, nil
}

// SessionForOrigin returns the newest open keyed session for profile in chat (and thread if given), using case-insensitive
// ASCII comparison for surface. With a user filter, returns that user's newest session; without one, returns nil if multiple users match.
func (r routing) SessionForOrigin(ctx context.Context, profile, platform, chat string, thread, user *string) (string, error) {
	if platform == "" || chat == "" {
		return "", nil
	}
	query := `SELECT id, COALESCE(user_id, '') FROM sessions WHERE profile = ? AND LOWER(` + surfaceOf("sessions") + `) = LOWER(?)
		AND COALESCE(session_key, '') <> '' AND chat_id = ? AND ended_at IS NULL`
	args := []any{profile, platform, chat}
	if thread != nil {
		query += ` AND COALESCE(thread_id, '') = ?`
		args = append(args, *thread)
	}
	db, done, err := r.s.read(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	rows, err := db.QueryContext(ctx, query+` ORDER BY started_at DESC, id DESC`, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	wanted := ""
	if user != nil {
		wanted = *user
	}
	var newest string
	count, users := 0, map[string]bool{}
	for rows.Next() {
		var id, owner string
		if err := rows.Scan(&id, &owner); err != nil {
			return "", err
		}
		if count == 0 {
			newest = id
		}
		count++
		if wanted != "" && owner == wanted {
			return id, nil
		}
		if trimmed := strings.TrimSpace(owner); trimmed != "" {
			users[trimmed] = true
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	switch {
	case count == 0:
		return "", nil
	case wanted != "" && count > 1:
		return "", nil
	case wanted == "" && len(users) > 1:
		return "", nil
	}
	return newest, nil
}
