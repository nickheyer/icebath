package sessions

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// API route binding operations: transactional binding, receipt lookup, declared-key inspection, and profile-rename migration.
// Only the authenticated API edge binds an API source.

// BindAPI binds an API session route, registry key, and receipt in a single validated transaction.
func (b bindings) BindAPI(ctx context.Context, epoch authority.Epoch, binding authority.NewAPIBinding, gate authority.Gate,
	walkedFrom string) error {
	if err := binding.Validate(); err != nil {
		return err
	}
	profile, ok := bindingText(binding.Receipt["profile_id"])
	if !ok || profile == "" {
		return fault.Refuse(fault.ReasonInvalidParams, "receipt.profile_id", "receipt profile_id must be a non-empty string")
	}
	user, _ := bindingText(binding.Origin["user_id"])
	session := binding.Session
	var wrote bool
	err := b.s.write(ctx, func(tx *sql.Tx) error {
		wrote = false
		if err := b.s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		if err := gate.Raise(); err != nil {
			return err
		}
		if retired, err := retiredIn(ctx, tx, session); err != nil || retired {
			if err == nil {
				err = fault.Refuse(fault.ReasonNotFound, "session_id", "session was deleted")
			}
			return err
		}
		// Reject if passed tombstone fences expired after the pre-transaction chain walk, which would split the lineage.
		if walkedFrom != "" {
			kept, err := keepPassedFences(ctx, tx, authority.APIChain{Session: walkedFrom}, session)
			if err != nil {
				return err
			}
			if !kept {
				return fault.Refuse(fault.ReasonChainMoved, "session_id", "retired session in chain expired after chain walk")
			}
		}
		stored, found, err := apiReceipt(ctx, tx, session)
		switch {
		case err != nil:
			return err
		case found && stored.Source != binding.Source:
			return fault.Refuse(fault.ReasonPermissionDenied, "storage_source", "session is bound to a different storage source")
		case found && binding.Declared != "" && stored.Declared != binding.Declared:
			return fault.Refuse(fault.ReasonAdmissionConflict, "declared_key", "session is bound under a different declared key")
		case found:
			return nil
		}
		var register []string
		if binding.Declared != "" {
			if err := declaredFree(ctx, tx, binding.Declared, session); err != nil {
				return err
			}
			register = append(register, binding.Declared)
		}
		var surface, key string
		var title sql.NullString
		// Room titles are unique per profile; use existing row's profile when present, or the receipt's profile for new rows.
		within := profile
		err = tx.QueryRowContext(ctx, `SELECT surface, COALESCE(session_key, ''), title, profile FROM sessions WHERE id = ?`, session).Scan(
			&surface, &key, &title, &within)
		exists := err == nil
		switch {
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			return err
		case exists && surface != binding.Source:
			return fault.Refuse(fault.ReasonPermissionDenied, "storage_source", "session belongs to a different source")
		}
		if binding.Source == authority.RoomSource {
			if exists && (!title.Valid || title.String != binding.Title) {
				return fault.Refuse(fault.ReasonAdmissionConflict, "title", "session has a different room title")
			}
			// idx_sessions_title_unique scopes titles per profile, allowing room members in different profiles to share titles.
			var one int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE profile = ? AND title = ? AND id <> ? LIMIT 1`, within, binding.Title,
				session).Scan(&one)
			switch {
			case err == nil:
				return fault.Refuse(fault.ReasonAdmissionConflict, "title", "another session in profile holds room title")
			case !errors.Is(err, sql.ErrNoRows):
				return err
			}
		}
		receipt := maps.Clone(binding.Receipt)
		// Persist resolved declared_key in the receipt so retries observe the same key even when omitted by the caller.
		if binding.Declared != "" {
			receipt["declared_key"] = binding.Declared
		}
		// Existing rows with an alternate session_key may adopt the new route only if it matches the declared or caller key,
		// registering that key in api_conversations for subsequent lookups.
		if exists && key != "" && key != binding.Route {
			adopted := binding.Declared
			if adopted == "" {
				adopted = binding.Caller
			}
			if adopted == "" || key != adopted {
				return fault.Refuse(fault.ReasonAdmissionConflict, "session_key", "session has a different session key")
			}
			if err := declaredFree(ctx, tx, adopted, session); err != nil {
				return err
			}
			register = append(register, adopted)
			receipt["declared_key"] = adopted
		}
		var entry string
		err = tx.QueryRowContext(ctx, `SELECT entry_json FROM gateway_routing WHERE scope = '' AND session_key = ?`, binding.Route).Scan(&entry)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		default:
			if err := takeRouteBack(ctx, tx, entry, session); err != nil {
				return err
			}
		}
		origin, err := authority.StoredObject(binding.Origin)
		if err != nil {
			return err
		}
		routed, err := authority.StoredObject(binding.Entry)
		if err != nil {
			return err
		}
		stamp, err := authority.StoredObject(receipt)
		if err != nil {
			return err
		}
		started := seconds(binding.Started)
		var titleSource any
		if binding.Title != "" {
			titleSource = sessions.TitleUser
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, profile, source, surface, created_by, conversation_id, title, title_source,
			hidden, started_at) VALUES (?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?) ON CONFLICT(id) DO NOTHING`, session, profile, binding.Source,
			binding.Source, b.s.self(), session, binding.Title, titleSource, boolInt(binding.Source == authority.RoomSource), started); err != nil {
			return err
		}
		if err := b.s.check(ctx, tx, session, false); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET session_key = ?, chat_id = ?, user_id = ?, chat_type = 'dm', origin_json = ?
			WHERE id = ?`, binding.Route, session, user, origin, session); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO gateway_routing (scope, session_key, entry_json, updated_at) VALUES ('', ?, ?, ?)
			ON CONFLICT(scope, session_key) DO UPDATE SET entry_json = excluded.entry_json`, binding.Route, routed, started); err != nil {
			return err
		}
		for _, declared := range register {
			if _, err := tx.ExecContext(ctx, `INSERT INTO api_conversations (declared_key, session_id) VALUES (?, ?)
				ON CONFLICT(declared_key) DO NOTHING`, declared, session); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO api_bindings (session_id, receipt_json) VALUES (?, ?)`, session, stamp); err != nil {
			return err
		}
		wrote = true
		return nil
	})
	if err != nil {
		return typed(err, session)
	}
	if wrote {
		b.s.changed(session)
	}
	return nil
}

// apiReceipt loads the stored API binding receipt for session, or returns false if none exists.
func apiReceipt(ctx context.Context, q querier, session string) (authority.APIBinding, bool, error) {
	var stored string
	err := q.QueryRowContext(ctx, `SELECT receipt_json FROM api_bindings WHERE session_id = ?`, session).Scan(&stored)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return authority.APIBinding{}, false, nil
	case err != nil:
		return authority.APIBinding{}, false, err
	}
	binding, err := authority.ReadAPIBinding(stored)
	return binding, err == nil, err
}

// declaredFree returns admission_conflict if declared conversation key is already registered to a different session.
func declaredFree(ctx context.Context, q querier, key, session string) error {
	holder, found, err := declaredSession(ctx, q, key)
	switch {
	case err != nil:
		return err
	case found && holder != session:
		return fault.Refuse(fault.ReasonAdmissionConflict, "declared_key", "declared conversation key is already assigned to another session")
	}
	return nil
}

// declaredSession returns the session ID registered to key, or false if unregistered.
func declaredSession(ctx context.Context, q querier, key string) (string, bool, error) {
	var session string
	err := q.QueryRowContext(ctx, `SELECT session_id FROM api_conversations WHERE declared_key = ?`, key).Scan(&session)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return session, err == nil, err
}

// takeRouteBack rejects taking over a route if entry points to another session that already has an api_bindings record.
// Unbound replacement sessions (left over after healing a stale route) yield the route back while retaining their transcripts.
func takeRouteBack(ctx context.Context, tx *sql.Tx, entry, session string) error {
	decoded, err := jsonx.DecodeLoose([]byte(entry))
	object, isObject := decoded.(*jsonx.Object)
	if err != nil || !isObject {
		return fault.Refuse(fault.ReasonStorageUnavailable, "entry_json", "stored routing entry is not a JSON object")
	}
	named, found := object.Get("session_id")
	if !found {
		return fault.Refuse(fault.ReasonStorageUnavailable, "entry_json", "stored routing entry is missing session_id")
	}
	if jsonx.Equal(named, session) {
		return nil
	}
	holder, ok := bindingText(named)
	if !ok {
		return fault.Refuse(fault.ReasonAdmissionConflict, "route", "route is assigned to another session")
	}
	var one int
	switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM api_bindings WHERE session_id = ?`, holder).Scan(&one); {
	case err == nil:
		return fault.Refuse(fault.ReasonAdmissionConflict, "route", "route is assigned to another bound session")
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	log.Warn().Str("session", session).Str("holder", holder).Msg("Reclaimed API route from unbound session")
	return nil
}

// bindingText converts v to string when JSON decoding classifies it as a string.
func bindingText(v any) (string, bool) {
	if jsonx.KindOf(v) != jsonx.KindStr {
		return "", false
	}
	text, err := jsonx.PyStr(v)
	return text, err == nil
}

// APIBinding returns the stored API binding receipt for session, or nil if absent.
func (b bindings) APIBinding(ctx context.Context, session string) (*authority.APIBinding, error) {
	db, done, err := b.s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	binding, found, err := apiReceipt(ctx, db, session)
	if err != nil || !found {
		return nil, err
	}
	return &binding, nil
}

// DeclaredSession returns the session ID registered to key, or false if unregistered.
func (b bindings) DeclaredSession(ctx context.Context, key string) (string, bool, error) {
	db, done, err := b.s.read(ctx)
	if err != nil {
		return "", false, err
	}
	defer done()
	return declaredSession(ctx, db, key)
}

// DeclaredGenerations returns all registered sessions for declared conversation key base, keyed by generation number.
// Range bounds > base+":" and < base+";" scan only base's generation keys under BINARY collation.
func (b bindings) DeclaredGenerations(ctx context.Context, base string) (map[int]string, error) {
	db, done, err := b.s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT declared_key, session_id FROM api_conversations WHERE declared_key = ?
		OR (declared_key > ? AND declared_key < ?)`, base, base+":", base+";")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	held := map[int]string{}
	for rows.Next() {
		var key, session string
		if err := rows.Scan(&key, &session); err != nil {
			return nil, err
		}
		if n, ok := declaredGeneration(base, key); ok {
			held[n] = session
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return held, nil
}

// declaredGeneration parses the generation index (0 for base, or n >= 1 for GenerationRequest keys) from key.
func declaredGeneration(base, key string) (int, bool) {
	if key == base {
		return 0, true
	}
	digits, found := strings.CutPrefix(key, base+":")
	n, err := strconv.Atoi(digits)
	if !found || err != nil || n < 1 || authority.GenerationRequest(base, n) != key {
		return 0, false
	}
	return n, true
}

// moveReceipts updates stored API and local receipts in place when a profile is renamed, leaving invalid JSON unchanged.
// API receipts update profile_id/route/declared_key; local receipts update route and entry metadata while preserving
// the original profile derived into session IDs (for lineage checks and ReleaseHandedOff).
func moveReceipts(ctx context.Context, tx *sql.Tx, old, renamed string) error {
	oldNS, newNS := namespace(old), namespace(renamed)
	// Profile names and namespaces contain unescaped ASCII characters, so raw SQL substring checks find affected receipts.
	named := `"` + old + `"`
	rows, err := tx.QueryContext(ctx, `SELECT session_id, receipt_json FROM api_bindings WHERE instr(receipt_json, ?) > 0
		OR instr(receipt_json, ?) > 0`, oldNS, named)
	if err != nil {
		return err
	}
	receipts := map[string]string{}
	for rows.Next() {
		var session, stored string
		if err := rows.Scan(&session, &stored); err != nil {
			rows.Close()
			return err
		}
		receipts[session] = stored
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, session := range slices.Sorted(maps.Keys(receipts)) {
		moved, changed, err := restamped(receipts[session], func(receipt *jsonx.Object) bool {
			changed := false
			if profile, ok := receipt.Value("profile_id").(string); ok && profile == old {
				receipt.Set("profile_id", renamed)
				changed = true
			}
			for _, field := range [...]string{"route", "declared_key"} {
				if key, ok := receipt.Value(field).(string); ok && rekeyed(key, oldNS, newNS) != key {
					receipt.Set(field, rekeyed(key, oldNS, newNS))
					changed = true
				}
			}
			if entry, ok := receipt.Value("entry").(*jsonx.Object); ok && rekeyEntry(entry, old, renamed, oldNS, newNS) {
				changed = true
			}
			return changed
		})
		if err != nil {
			return err
		}
		if !changed {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE api_bindings SET receipt_json = ? WHERE session_id = ?`, moved, session); err != nil {
			return err
		}
	}
	rows, err = tx.QueryContext(ctx, `SELECT session_id, route, entry_json FROM session_receipts WHERE substr(route, 1, ?) = ?
		OR instr(entry_json, ?) > 0 OR instr(entry_json, ?) > 0`, len(oldNS), oldNS, oldNS, named)
	if err != nil {
		return err
	}
	type local struct{ session, route, entry string }
	var locals []local
	for rows.Next() {
		var l local
		if err := rows.Scan(&l.session, &l.route, &l.entry); err != nil {
			rows.Close()
			return err
		}
		locals = append(locals, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, l := range locals {
		entry, changed, err := restamped(l.entry, func(entry *jsonx.Object) bool {
			return rekeyEntry(entry, old, renamed, oldNS, newNS)
		})
		if err != nil {
			return err
		}
		route := rekeyed(l.route, oldNS, newNS)
		if !changed && route == l.route {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE session_receipts SET route = ?, entry_json = ? WHERE session_id = ?`, route, entry,
			l.session); err != nil {
			return err
		}
	}
	return nil
}

// rekeyEntry updates profile, session_key, and origin.profile on a routing entry JSON object for a profile rename.
func rekeyEntry(entry *jsonx.Object, old, renamed, oldNS, newNS string) bool {
	changed := false
	if profile, ok := entry.Value("profile").(string); ok && profile == old {
		entry.Set("profile", renamed)
		changed = true
	}
	if key, ok := entry.Value("session_key").(string); ok && rekeyed(key, oldNS, newNS) != key {
		entry.Set("session_key", rekeyed(key, oldNS, newNS))
		changed = true
	}
	if origin, ok := entry.Value("origin").(*jsonx.Object); ok {
		if profile, ok := origin.Value("profile").(string); ok && profile == old {
			origin.Set("profile", renamed)
			changed = true
		}
	}
	return changed
}

// restamped applies edit to a canonical JSON object string and re-encodes it if modified, returning false if unchanged or non-object.
func restamped(text string, edit func(*jsonx.Object) bool) (string, bool, error) {
	decoded, err := jsonx.DecodeLoose([]byte(text))
	object, isObject := decoded.(*jsonx.Object)
	if err != nil || !isObject || object == nil || !edit(object) {
		return text, false, nil
	}
	stored, err := authority.StoredObject(object)
	if err != nil {
		return "", false, err
	}
	return stored, true, nil
}
