package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// peerStamped sets the chat peer of a session row: the chat app and session key, the user, chat, chat kind and thread, each empty one
// stored as none, and the display name, origin and transport profile only when they are given. It binds those nine values in that order,
// and the statement that runs it adds the rows it reaches
const peerStamped = `UPDATE sessions SET surface = ?, session_key = ?, user_id = NULLIF(?, ''), chat_id = NULLIF(?, ''),
	chat_type = NULLIF(?, ''), thread_id = NULLIF(?, ''), display_name = COALESCE(NULLIF(?, ''), display_name),
	origin_json = COALESCE(NULLIF(?, ''), origin_json), transport_profile = COALESCE(NULLIF(?, ''), transport_profile)`

// peerInserted makes the row of a session that a stamp names and the store does not have, with the chat identity of the stamp, the
// chat app as the source that made it and as its surface, this process as its maker, and its start now. It runs in the write whose stamp
// found no row, and a row that is there all the same keeps what it holds and takes only the chat identity it left empty. It binds the
// id, the profile, the chat app, the process key, the session key, the user, chat, chat kind, thread, display name, origin and transport
// profile, and the start
const peerInserted = `INSERT INTO sessions (id, profile, source, surface, created_by, conversation_id, session_key, user_id, chat_id, chat_type,
	thread_id, display_name, origin_json, transport_profile, started_at) VALUES (?1, ?2, ?3, ?3, ?4, ?1, ?5, NULLIF(?6, ''), NULLIF(?7, ''),
	NULLIF(?8, ''), NULLIF(?9, ''), NULLIF(?10, ''), NULLIF(?11, ''), NULLIF(?12, ''), ?13)
	ON CONFLICT(id) DO UPDATE SET session_key = COALESCE(sessions.session_key, excluded.session_key),
		chat_id = COALESCE(sessions.chat_id, excluded.chat_id), chat_type = COALESCE(sessions.chat_type, excluded.chat_type),
		thread_id = COALESCE(sessions.thread_id, excluded.thread_id), display_name = COALESCE(sessions.display_name, excluded.display_name),
		origin_json = COALESCE(sessions.origin_json, excluded.origin_json),
		transport_profile = COALESCE(sessions.transport_profile, excluded.transport_profile)`

// StampPeer stamps the chat peer on the session in one write. The surface is stored the way every writer of a session stores one
// (surfaceName). Without stamp.Ancestors a session the store does not have is inserted in stamp.Profile, the default profile for an empty
// one, with no retirement check, so a deleted id comes back with the stamp. With stamp.Ancestors the stamp reaches the session and every
// compression ancestor (compressionAncestry) and inserts nothing, and with stamp.Messaging too, every local conversation whose receipt's
// current target the stamp reached is handed to the chat lane in the same write (movedReceipts, handOff). Every session whose row the
// write changed is reported changed after the commit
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
			if _, err := tx.ExecContext(ctx, compressionAncestry+` `+peerStamped+` WHERE id IN (SELECT id FROM compression_lineage)`,
				append([]any{id}, identity...)...); err != nil {
				return err
			}
			rows, err := tx.QueryContext(ctx, compressionAncestry+` SELECT lineage.id FROM compression_lineage lineage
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

// LatestPeer reads the session the chat peer takes up again in one read: the latest one of its session key (peerByKey), and only when
// there is none and the peer names both a chat and a chat kind, the latest one with messages of its user, chat, chat kind and thread
// (peerByTuple). The chat app is matched the way every writer stores it (surfaceName). The session comes with its helper usage and its
// live owner, the way a read of one session gives them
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

// latestPeer runs the reads of LatestPeer and returns the session with its helper usage and whether it holds messages, or nil
func latestPeer(ctx context.Context, q querier, profile, surface, key string, peer *sessionsv1.Peer) (*sessionsv1.Session, bool, error) {
	var messages bool
	session, err := scan(q.QueryRowContext(ctx, peerByKey, profile, key, surface), &messages)
	if errors.Is(err, sql.ErrNoRows) {
		if peer.GetChatId() == "" || peer.GetChatType() == "" {
			return nil, false, nil
		}
		session, err = scan(q.QueryRowContext(ctx, peerByTuple, profile, surface, peer.GetUserId(), peer.GetChatId(), peer.GetChatType(),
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

// SessionForOrigin reads the open keyed sessions of the profile in the chat, and in the thread when one is given, newest first, in one
// read, and picks among them by upstream's rule: with a user, the newest session of that exact user, else none of several sessions;
// without one, none when the sessions carry more than one user, a user read without surrounding space and an empty one counting as none.
// Otherwise the newest session. The chat app is compared under SQLite's LOWER, which folds ASCII letters only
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
