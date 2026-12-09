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

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// API route bindings: the one write that binds an API session to its route with its row, its routing entry, its declared conversation
// key and its receipt, the read of the stored receipt, the reads of the declared key registry, and the move of the receipts with a
// renamed profile. Only the authenticated API edge binds an API source, never a public RPC

// BindAPI binds an API route in one write, in the order the contract gives, after the binding is validated. A refusal writes nothing
func (b bindings) BindAPI(ctx context.Context, epoch authority.Epoch, binding authority.NewAPIBinding, gate authority.Gate,
	walkedFrom string) error {
	if err := binding.Validate(); err != nil {
		return err
	}
	profile, ok := bindingText(binding.Receipt["profile_id"])
	if !ok || profile == "" {
		return fault.Refuse(fault.ReasonInvalidParams, "receipt.profile_id", "the receipt must name the profile of the session as text")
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
				err = fault.Refuse(fault.ReasonNotFound, "session_id", "the session with this id was deleted")
			}
			return err
		}
		// The walk ran before this write, and a sweep's marker it passed may have aged out since. Binding the successor then would
		// split the chain, because the next walk would stop at its root
		if walkedFrom != "" {
			kept, err := keepPassedFences(ctx, tx, authority.APIChain{Session: walkedFrom}, session)
			if err != nil {
				return err
			}
			if !kept {
				return fault.Refuse(fault.ReasonChainMoved, "session_id", "a deleted session of this chain left the store since the walk")
			}
		}
		stored, found, err := apiReceipt(ctx, tx, session)
		switch {
		case err != nil:
			return err
		case found && stored.Source != binding.Source:
			return fault.Refuse(fault.ReasonPermissionDenied, "storage_source", "the session is bound for another storage source")
		case found && binding.Declared != "" && stored.Declared != binding.Declared:
			return fault.Refuse(fault.ReasonAdmissionConflict, "declared_key", "the session is bound under another declared key")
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
		// The profile the session is in, whose sessions share no title: the profile of its row, and the one the receipt names for a row
		// this bind inserts
		within := profile
		err = tx.QueryRowContext(ctx, `SELECT surface, COALESCE(session_key, ''), title, profile FROM sessions WHERE id = ?`, session).Scan(
			&surface, &key, &title, &within)
		exists := err == nil
		switch {
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			return err
		case exists && surface != binding.Source:
			return fault.Refuse(fault.ReasonPermissionDenied, "storage_source", "a session with this id belongs to another source")
		}
		if binding.Source == authority.RoomSource {
			if exists && (!title.Valid || title.String != binding.Title) {
				return fault.Refuse(fault.ReasonAdmissionConflict, "title", "the session carries another room title")
			}
			// A title is held within one profile (idx_sessions_title_unique), so the member of a room in another profile keeps the
			// same room title on its own session
			var one int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE profile = ? AND title = ? AND id <> ? LIMIT 1`, within, binding.Title,
				session).Scan(&one)
			switch {
			case err == nil:
				return fault.Refuse(fault.ReasonAdmissionConflict, "title", "another session of the profile holds the room title")
			case !errors.Is(err, sql.ErrNoRows):
				return err
			}
		}
		receipt := maps.Clone(binding.Receipt)
		// The stored receipt names the declared key that the registry gives the session, also when the caller left it out of the receipt,
		// so the same bind sent again meets the key it declared and is not refused as a bind under another key
		if binding.Declared != "" {
			receipt["declared_key"] = binding.Declared
		}
		// A row that carries a session key other than the route adopts the route only under that key, declared by the request or
		// checked as its own, which the registry keeps so a later request that selects the conversation by it still finds the row
		if exists && key != "" && key != binding.Route {
			adopted := binding.Declared
			if adopted == "" {
				adopted = binding.Caller
			}
			if adopted == "" || key != adopted {
				return fault.Refuse(fault.ReasonAdmissionConflict, "session_key", "the session carries another session key")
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

// apiReceipt returns the stored API binding receipt of the session, and false when there is none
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

// declaredFree refuses the declared conversation key as admission_conflict when the registry gives it to a session other than this one
func declaredFree(ctx context.Context, q querier, key, session string) error {
	holder, found, err := declaredSession(ctx, q, key)
	switch {
	case err != nil:
		return err
	case found && holder != session:
		return fault.Refuse(fault.ReasonAdmissionConflict, "declared_key", "another session holds this declared conversation key")
	}
	return nil
}

// declaredSession returns the session the declared conversation key is registered to, and false when it is registered to none
func declaredSession(ctx context.Context, q querier, key string) (string, bool, error) {
	var session string
	err := q.QueryRowContext(ctx, `SELECT session_id FROM api_conversations WHERE declared_key = ?`, key).Scan(&session)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return session, err == nil, err
}

// takeRouteBack refuses the route of an API session as admission_conflict when its stored entry names another session that has an API
// binding of its own. The route is derived from the caller's id, so only the heal of a stale route names another session on it, and
// that replacement has no binding: the caller takes the route back, used or not, and the replacement keeps its transcript under its
// own id
func takeRouteBack(ctx context.Context, tx *sql.Tx, entry, session string) error {
	decoded, err := jsonx.DecodeLoose([]byte(entry))
	object, isObject := decoded.(*jsonx.Object)
	if err != nil || !isObject {
		return fault.Refuse(fault.ReasonStorageUnavailable, "entry_json", "the stored routing entry of the route is not a JSON object")
	}
	named, found := object.Get("session_id")
	if !found {
		return fault.Refuse(fault.ReasonStorageUnavailable, "entry_json", "the stored routing entry of the route names no session")
	}
	if jsonx.Equal(named, session) {
		return nil
	}
	holder, ok := bindingText(named)
	if !ok {
		return fault.Refuse(fault.ReasonAdmissionConflict, "route", "another session holds this route")
	}
	var one int
	switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM api_bindings WHERE session_id = ?`, holder).Scan(&one); {
	case err == nil:
		return fault.Refuse(fault.ReasonAdmissionConflict, "route", "another bound session holds this route")
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	log.Warn().Str("session", session).Str("holder", holder).Msg("API route taken back from a session that has no binding of its own")
	return nil
}

// bindingText returns v as text when Python reads v as a str
func bindingText(v any) (string, bool) {
	if jsonx.KindOf(v) != jsonx.KindStr {
		return "", false
	}
	text, err := jsonx.PyStr(v)
	return text, err == nil
}

// APIBinding returns the stored API binding receipt of the session, and nil when there is none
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

// DeclaredSession returns the session the declared conversation key is registered to, and false when it is registered to none
func (b bindings) DeclaredSession(ctx context.Context, key string) (string, bool, error) {
	db, done, err := b.s.read(ctx)
	if err != nil {
		return "", false, err
	}
	defer done()
	return declaredSession(ctx, db, key)
}

// DeclaredGenerations returns every generation of the declared conversation key base that the store holds, by its number, with the
// session each one is registered to. One read covers the key range of base: base itself, and the keys that go on past base and a colon,
// which under the BINARY collation of declared_key are exactly the keys above base+":" and below base+";", read through its primary key
// index. Of those, only a key that GenerationRequest writes names a generation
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

// declaredGeneration returns the number of the generation of base that the declared key names: 0 for base itself, and n for the key
// authority.GenerationRequest writes for n from 1. Any other key names none, such as base:01, base:+1, base:0, base:x or base:1:1, the
// first generation of another base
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

// moveReceipts moves the receipts of a renamed profile's conversations to its new name inside the rename's write, so each one names what
// the rename moved: the rows' session keys, the routing index and the declared key registry. An API receipt takes the new name as its
// profile, and its route, its declared key and its routing entry follow. A room's identity stays, because the session id is derived from
// it (authority.RoomID). A local receipt takes its route and its routing entry along, so a route that moved never reads as a chat lane
// that took the conversation over (ReleaseHandedOff), and it keeps its profile, because its session id is derived from that
// (authority.LocalID) and the lineage check reads it so. A receipt that does not read as a JSON object is left as it is
func moveReceipts(ctx context.Context, tx *sql.Tx, old, renamed string) error {
	oldNS, newNS := namespace(old), namespace(renamed)
	// A receipt that names the old profile or holds a key of its namespace holds that text as it is: a profile name and its namespace
	// are ASCII without a quote or a backslash, which the stored JSON never escapes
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

// rekeyEntry moves a routing entry to the renamed profile the way rekeyJSON moves the entries of the routing index: its profile, its
// session key and the profile of its origin. It reports whether the entry changed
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

// restamped returns the stored JSON object text with edit applied, in the canonical form the store writes receipts in, and false with
// the text unchanged when edit changed nothing or the text is no JSON object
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
