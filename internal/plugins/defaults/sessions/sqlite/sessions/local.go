package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Local session creation receipts across session_receipts and session_receipt_segments: reserving rows/routes/frozen policy, reading and
// advancing receipts on reset or compression, adopting unreceipted compression steps, and idle closing. Adoption arms live in adopted.go
// and lineage validation rules in lineage_root.go.

// Reserve atomically creates the session row, gateway routing entry, and creation receipt, or replays a matching request retry.
func (b bindings) Reserve(ctx context.Context, epoch authority.Epoch, binding authority.NewBinding, request map[string]any,
	owner *authority.OwnerRule) (authority.Reserved, error) {
	if err := binding.Validate(); err != nil {
		return authority.Reserved{}, err
	}
	client := request
	if client == nil {
		if env, present := binding.Policy["client_env_json"]; present && jsonx.KindOf(env) != jsonx.KindNone {
			return authority.Reserved{}, fault.Refuse(fault.ReasonInvalidParams, "client_request",
				"client_request must supply client_env when client_env_json is frozen")
		}
		client = map[string]any{}
	}
	receipt, err := reserved(binding)
	if err != nil {
		return authority.Reserved{}, err
	}
	stamp, _ := bindingText(binding.Entry["created_at"])
	created, err := authority.ParseISO(stamp)
	if err != nil {
		return authority.Reserved{}, err
	}
	origin, err := authority.StoredObject(receipt.Entry["origin"])
	if err != nil {
		return authority.Reserved{}, err
	}
	routed, err := authority.StoredObject(receipt.Entry)
	if err != nil {
		return authority.Reserved{}, err
	}
	var settings any
	if len(binding.Settings) > 0 {
		text, err := authority.StoredObject(binding.Settings)
		if err != nil {
			return authority.Reserved{}, err
		}
		settings = text
	}
	originChat, _ := receipt.Entry["origin"].(map[string]any)
	session := binding.Session
	var out authority.Reserved
	err = b.s.write(ctx, func(tx *sql.Tx) error {
		out = authority.Reserved{}
		if err := b.s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		saved, found, err := fullReceipt(ctx, tx, session)
		if err != nil {
			return err
		}
		if found {
			same, err := sameCreate(saved, receipt, client)
			switch {
			case err != nil:
				return err
			case !same:
				return fault.Refuse(fault.ReasonInvalidParams, "request_id", "resumed request_id must match the original frozen request")
			}
			out = authority.Reserved{Binding: saved}
			return nil
		}
		// Reject retired session IDs so create or schedule retries never resurrect a deleted session.
		retired, err := retiredIn(ctx, tx, session)
		switch {
		case err != nil:
			return err
		case retired:
			return fault.Refuse(fault.ReasonNotFound, "session_id", "session was deleted")
		}
		var one int
		if binding.Adopted == "" {
			switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, session).Scan(&one); {
			case err == nil:
				return fault.Refuse(fault.ReasonStorageUnavailable, "session_id", "session row exists without a creation receipt")
			case !errors.Is(err, sql.ErrNoRows):
				return err
			}
		}
		switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM gateway_routing WHERE scope = '' AND session_key = ?`, binding.Route).Scan(&one); {
		case err == nil:
			return fault.Refuse(fault.ReasonAdmissionConflict, "route", "route is already bound to another session")
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if binding.Adopted != "" {
			if err := b.s.bindAdopted(ctx, tx, binding, origin, owner); err != nil {
				return err
			}
		}
		// Validate chat_id after fence, replay, deletion, route, and adoption checks so errors follow precedence order.
		chat, ok := chatValue(originChat["chat_id"])
		if !ok {
			return fault.Refuse(fault.ReasonInvalidParams, "entry.origin.chat_id",
				"chat_id must be a string, finite float, boolean, or int64")
		}
		started := seconds(created)
		source, _ := bindingText(binding.Policy["source"])
		if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, profile, source, surface, created_by, conversation_id, user_id, session_key,
			chat_id, chat_type, model_config, model, cwd, origin_json, started_at, project_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'dm', ?, ?, ?, ?,
			?, ?) ON CONFLICT(id) DO NOTHING`, session, binding.Profile, cmp.Or(binding.CreatedSource, source), source, b.s.self(), session,
			string(binding.Principal), binding.Route, chat, settings, textOrNull(binding.Policy["model"]), rowCwd(binding.Policy), origin,
			started, rowProject(binding.Policy)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO gateway_routing (scope, session_key, entry_json, updated_at) VALUES ('', ?, ?, ?)`,
			binding.Route, routed, started); err != nil {
			return err
		}
		if err := writeReceipt(ctx, tx, receipt, binding.Lineage != nil, true); err != nil {
			return err
		}
		out = authority.Reserved{Binding: receipt, Created: true}
		return nil
	})
	if err != nil {
		return authority.Reserved{}, typed(err, session)
	}
	if out.Created {
		b.s.changed(session)
	}
	return out, nil
}

// reserved builds the normalized authority.Binding via canonical JSON round-trip so Reserve matches subsequent fullReceipt reads.
func reserved(binding authority.NewBinding) (authority.Binding, error) {
	stored := map[string]any{
		"profile_id": binding.Profile, "principal_id": string(binding.Principal), "request_id": binding.Request,
		"session_id": binding.Session, "route": binding.Route,
	}
	for key, value := range map[string]map[string]any{"entry": binding.Entry, "policy": binding.Policy} {
		text, err := authority.StoredObject(value)
		if err != nil {
			return authority.Binding{}, err
		}
		if stored[key], err = jsonx.DecodeLoose([]byte(text)); err != nil {
			return authority.Binding{}, fault.Refuse(fault.ReasonInvalidParams, key, "value is not valid JSON")
		}
	}
	if binding.Lineage != nil {
		stored["lineage"] = listOf(binding.Lineage)
	}
	if binding.Adopted != "" {
		stored["adopted_session_id"] = binding.Adopted
	}
	receipt, err := authority.ReadBinding(stored)
	if err != nil {
		return authority.Binding{}, fault.Refuse(fault.ReasonInvalidParams, "receipt", "invalid creation receipt")
	}
	return receipt, nil
}

// sameCreate checks whether a retry matches the stored creation receipt (upstream same_create_retry), validating request_json,
// client_env_rules_json, sent client_env, and client_env_json in fixed precedence order.
func sameCreate(saved, receipt authority.Binding, client map[string]any) (bool, error) {
	if saved.Profile != receipt.Profile || saved.Principal != receipt.Principal || saved.Request != receipt.Request ||
		saved.Session != receipt.Session || saved.Route != receipt.Route {
		return false, nil
	}
	request, ok := bindingText(saved.Policy["request_json"])
	if !ok {
		return false, fault.Refuse(fault.ReasonStorageUnavailable, "request_json", "stored policy is missing request_json")
	}
	retry, _ := bindingText(receipt.Policy["request_json"])
	same, err := sessions.SameCreateRequest(request, retry)
	if err != nil || !same {
		return false, err
	}
	env, rules := saved.Policy["client_env_json"], saved.Policy["client_env_rules_json"]
	value, sent := client["client_env"]
	if jsonx.KindOf(env) == jsonx.KindNone || !sent {
		return jsonx.KindOf(env) == jsonx.KindNone && !sent, nil
	}
	frozen := sessions.Frozen{Request: request}
	if jsonx.KindOf(rules) != jsonx.KindNone {
		text, ok := bindingText(rules)
		if !ok {
			return false, fault.Refuse(fault.ReasonStorageUnavailable, "client_env_rules_json",
				"stored client_env_rules_json must be string or null")
		}
		frozen.Rules = &text
	}
	if text, ok := bindingText(env); ok {
		frozen.Env = &text
		return sessions.SameClientEnv(frozen, client)
	}
	// Evaluate rules and sent client_env before rejecting an invalid non-string client_env_json value.
	null := "null"
	frozen.Env = &null
	if _, err := sessions.SameClientEnv(frozen, client); err != nil {
		return false, err
	}
	if frozen.Rules != nil {
		if _, err := jsonx.DecodeLoose([]byte(*frozen.Rules)); err != nil {
			return false, nil
		}
	}
	if _, err := sessions.NormaliseClientEnv(value, nil); err != nil {
		return false, nil
	}
	return false, fault.Refuse(fault.ReasonStorageUnavailable, "client_env_json",
		"stored client_env_json must be string or null")
}

// rowCwd resolves the cwd metadata stored on the session row from row_cwd (mapping empty string to NULL) or fallback policy cwd.
func rowCwd(policy map[string]any) any {
	if value, present := requestValue(policy, "row_cwd"); present {
		if text, ok := bindingText(value); ok {
			if text == "" {
				return nil
			}
			return text
		}
	}
	return textOrNull(policy["cwd"])
}

// rowProject returns non-blank project_id metadata from the frozen create request, or nil.
func rowProject(policy map[string]any) any {
	value, _ := requestValue(policy, "project_id")
	if text, ok := bindingText(value); ok && jsonx.PyStrip(text) != "" {
		return text
	}
	return nil
}

// requestValue looks up key inside the frozen request_json object.
func requestValue(policy map[string]any, key string) (any, bool) {
	text, _ := bindingText(policy["request_json"])
	if text == "" {
		return nil, false
	}
	decoded, err := jsonx.DecodeLoose([]byte(text))
	object, ok := decoded.(*jsonx.Object)
	if err != nil || !ok {
		return nil, false
	}
	return object.Get(key)
}

func textOrNull(v any) any {
	if text, ok := bindingText(v); ok {
		return text
	}
	return nil
}

// chatValue normalizes origin chat_id values (string, bool, int64, finite float) into SQLite-bindable scalars.
func chatValue(v any) (any, bool) {
	switch jsonx.KindOf(v) {
	case jsonx.KindStr:
		text, ok := bindingText(v)
		return text, ok
	case jsonx.KindBool:
		if jsonx.Equal(v, true) {
			return int64(1), true
		}
		return int64(0), true
	case jsonx.KindInt:
		n, err := jsonx.PyInt(v)
		if err != nil || !n.IsInt64() {
			return nil, false
		}
		return n.Int64(), true
	case jsonx.KindFloat:
		f, err := jsonx.PyFloat(v)
		return f, err == nil
	}
	return nil, false
}

func listOf(ids []string) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}

// fullReceipt loads the stored creation receipt, lineage, and adoption flag for id, returning (zero, false, nil) if absent.
func fullReceipt(ctx context.Context, q querier, id string) (authority.Binding, bool, error) {
	var profile, principal, request, route, entry, policy string
	var lineage sql.NullString
	err := q.QueryRowContext(ctx, `SELECT profile, principal_id, request_id, route, entry_json, policy_json, lineage_json FROM session_receipts
		WHERE session_id = ?`, id).Scan(&profile, &principal, &request, &route, &entry, &policy, &lineage)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return authority.Binding{}, false, nil
	case err != nil:
		return authority.Binding{}, false, err
	}
	stored := map[string]any{"profile_id": profile, "principal_id": principal, "request_id": request, "session_id": id, "route": route}
	texts := map[string]string{"entry": entry, "policy": policy}
	if lineage.Valid {
		texts["lineage"] = lineage.String
	}
	for key, text := range texts {
		if stored[key], err = jsonx.DecodeLoose([]byte(text)); err != nil {
			return authority.Binding{}, false, fault.Refuse(fault.ReasonStorageUnavailable, key+"_json", "stored receipt field is invalid JSON")
		}
	}
	adopted, err := adoptedBound(ctx, q, id)
	if err != nil {
		return authority.Binding{}, false, err
	}
	if adopted {
		stored["adopted_session_id"] = id
	}
	receipt, err := authority.ReadBinding(stored)
	return receipt, err == nil, err
}

// writeReceipt inserts or updates a creation receipt and replaces its session_receipt_segments index rows.
func writeReceipt(ctx context.Context, tx *sql.Tx, receipt authority.Binding, withLineage, insert bool) error {
	entry, err := authority.StoredObject(receipt.Entry)
	if err != nil {
		return err
	}
	policy, err := authority.StoredObject(receipt.Policy)
	if err != nil {
		return err
	}
	var lineage any
	if withLineage {
		text, err := authority.Canonical(listOf(receipt.Lineage))
		if err != nil {
			return err
		}
		lineage = string(text)
	}
	if insert {
		_, err = tx.ExecContext(ctx, `INSERT INTO session_receipts (session_id, profile, principal_id, request_id, route, target_id, entry_json,
			policy_json, lineage_json, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, receipt.Session, receipt.Profile, string(receipt.Principal),
			receipt.Request, receipt.Route, receipt.Target(), entry, policy, lineage, now())
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE session_receipts SET target_id = ?, entry_json = ?, policy_json = ?, lineage_json = ? WHERE session_id = ?`,
			receipt.Target(), entry, policy, lineage, receipt.Session)
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_receipt_segments WHERE owner_id = ?`, receipt.Session); err != nil {
		return err
	}
	if !withLineage {
		return nil
	}
	for position, segment := range receipt.Lineage {
		var other string
		switch err := tx.QueryRowContext(ctx, `SELECT owner_id FROM session_receipt_segments WHERE segment_id = ?`, segment).Scan(&other); {
		case err == nil:
			return fault.Refuse(fault.ReasonStorageUnavailable, "lineage", "session "+segment+" belongs to another local receipt")
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO session_receipt_segments (segment_id, owner_id, position) VALUES (?, ?, ?)`, segment,
			receipt.Session, position); err != nil {
			return err
		}
	}
	return nil
}

// untrackedSteps collects unreceipted compression steps forward from tip, returning false if a cycle intersects lineage.
func untrackedSteps(ctx context.Context, q querier, tip string, lineage []string) ([]string, bool, error) {
	seen := map[string]bool{tip: true}
	for _, segment := range lineage {
		seen[segment] = true
	}
	var steps []string
	for at := tip; ; {
		step, err := compressionStep(ctx, q, at)
		switch {
		case err != nil:
			return nil, false, err
		case step == "":
			return steps, true, nil
		case seen[step]:
			return nil, false, nil
		}
		seen[step] = true
		steps = append(steps, step)
		at = step
	}
}

// adoptableSteps finds unreceipted compression continuations matching receipt's route/session/principal while the route still points to tip.
func adoptableSteps(ctx context.Context, q querier, receipt authority.Binding) ([]string, map[string]any, bool, error) {
	tip := receipt.Target()
	steps, ok, err := untrackedSteps(ctx, q, tip, receipt.Lineage)
	if err != nil || !ok || len(steps) == 0 {
		return nil, nil, false, err
	}
	for _, step := range steps {
		var key, chat, user sql.NullString
		if err := q.QueryRowContext(ctx, `SELECT session_key, chat_id, user_id FROM sessions WHERE id = ?`, step).Scan(&key, &chat, &user); err != nil {
			return nil, nil, false, err
		}
		if key.String != receipt.Route || chat.String != receipt.Session || user.String != string(receipt.Principal) ||
			!key.Valid || !chat.Valid || !user.Valid {
			return nil, nil, false, nil
		}
	}
	routed, valid, err := routedEntry(ctx, q, receipt.Route, tip)
	if err != nil || !valid {
		return nil, nil, false, err
	}
	return steps, routed, true, nil
}

func withSteps(receipt authority.Binding, steps []string) authority.Binding {
	moved := receipt
	moved.Entry = maps.Clone(receipt.Entry)
	moved.Entry["session_id"] = steps[len(steps)-1]
	moved.Lineage = append(slices.Clone(receipt.Lineage), steps...)
	return moved
}

// routedEntry reads the active gateway_routing entry for route if it still targets tip.
func routedEntry(ctx context.Context, q querier, route, tip string) (map[string]any, bool, error) {
	var stored string
	err := q.QueryRowContext(ctx, `SELECT entry_json FROM gateway_routing WHERE scope = '' AND session_key = ?`, route).Scan(&stored)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	decoded, err := jsonx.DecodeLoose([]byte(stored))
	if err != nil {
		return nil, false, fault.Refuse(fault.ReasonStorageUnavailable, "entry_json", "routing entry is invalid JSON")
	}
	if decoded == nil {
		return nil, false, nil
	}
	object, ok := decoded.(*jsonx.Object)
	if !ok {
		return nil, false, fault.Refuse(fault.ReasonStorageUnavailable, "entry_json", "routing entry must be a JSON object")
	}
	target, found := object.Get("session_id")
	switch {
	case !found:
		return nil, false, fault.Refuse(fault.ReasonStorageUnavailable, "entry_json", "routing entry is missing session_id")
	case !jsonx.Equal(target, tip):
		return nil, false, nil
	}
	entry := make(map[string]any, object.Len())
	for _, key := range object.Keys() {
		entry[key], _ = object.Get(key)
	}
	return entry, true, nil
}

// commitTarget updates gateway_routing, session_receipts, and runtime_revision when advancing a receipt target.
func commitTarget(ctx context.Context, tx *sql.Tx, receipt authority.Binding, routed map[string]any) error {
	entry, err := authority.StoredObject(routed)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE gateway_routing SET entry_json = ? WHERE scope = '' AND session_key = ?`, entry,
		receipt.Route); err != nil {
		return err
	}
	if err := writeReceipt(ctx, tx, receipt, true, false); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE sessions SET runtime_revision = runtime_revision + 1 WHERE id = ?`, receipt.Session)
	return err
}

// advanceReceipt advances a local conversation's creation receipt and routing entry from parent to child within tx.
func advanceReceipt(ctx context.Context, tx *sql.Tx, parent, child string, entry map[string]any) error {
	var logical, user, key string
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(chat_id, ''), COALESCE(user_id, ''), COALESCE(session_key, '') FROM sessions WHERE id = ?`,
		parent).Scan(&logical, &user, &key)
	if errors.Is(err, sql.ErrNoRows) || err == nil && logical == "" {
		return nil
	}
	if err != nil {
		return err
	}
	receipt, found, err := fullReceipt(ctx, tx, logical)
	if err != nil {
		return err
	}
	if !found {
		adopted, err := adoptedBound(ctx, tx, logical)
		switch {
		case err != nil:
			return err
		case adopted || strings.HasPrefix(logical, localPrefix):
			return fault.Refuse(fault.ReasonStorageUnavailable, "session_id", "local conversation creation receipt is missing")
		}
		return nil
	}
	if receipt.Session != logical || receipt.Target() != parent || string(receipt.Principal) != user || receipt.Route != key {
		return fault.Refuse(fault.ReasonStorageUnavailable, "receipt", "creation receipt does not match target session")
	}
	routed, valid, err := routedEntry(ctx, tx, receipt.Route, parent)
	switch {
	case err != nil:
		return err
	case !valid:
		return fault.Refuse(fault.ReasonAdmissionConflict, "route", "route no longer points to target session")
	}
	moved := maps.Clone(routed)
	if len(entry) > 0 {
		moved = maps.Clone(entry)
	}
	moved["session_id"] = child
	receipt.Entry = moved
	receipt.Lineage = append(slices.Clone(receipt.Lineage), child)
	if _, err := validTip(ctx, tx, receipt); err != nil {
		return err
	}
	return commitTarget(ctx, tx, receipt, moved)
}

// sameReceipt reports whether two bindings match field by field.
func sameReceipt(a, b authority.Binding) bool {
	return a.Profile == b.Profile && a.Principal == b.Principal && a.Request == b.Request && a.Session == b.Session && a.Route == b.Route &&
		a.Adopted == b.Adopted && slices.Equal(a.Lineage, b.Lineage) && jsonx.Equal(a.Entry, b.Entry) && jsonx.Equal(a.Policy, b.Policy)
}

// AdoptCompression records unreceipted compression continuations onto session's creation receipt and routing entry when expected matches.
func (b bindings) AdoptCompression(ctx context.Context, epoch authority.Epoch, session string, expected authority.Binding) error {
	var moved bool
	err := b.s.write(ctx, func(tx *sql.Tx) error {
		moved = false
		if err := b.s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		receipt, found, err := fullReceipt(ctx, tx, session)
		if err != nil {
			if isRefusal(err) {
				return nil
			}
			return err
		}
		if !found || !sameReceipt(receipt, expected) {
			return nil
		}
		steps, routed, adoptable, err := adoptableSteps(ctx, tx, receipt)
		if err != nil || !adoptable {
			return err
		}
		receipt = withSteps(receipt, steps)
		if _, err := validTip(ctx, tx, receipt); err != nil {
			return err
		}
		if err := b.s.check(ctx, tx, receipt.Session, false); err != nil {
			return err
		}
		routed["session_id"] = steps[len(steps)-1]
		if err := commitTarget(ctx, tx, receipt, routed); err != nil {
			return err
		}
		moved = true
		return nil
	})
	if err != nil {
		return typed(err, session)
	}
	if moved {
		b.s.changed(session)
	}
	return nil
}

func isRefusal(err error) bool {
	var refusal *fault.Refusal
	return errors.As(err, &refusal)
}

// ResetTarget performs a local /new reset in one transaction, creating the child session, ending parent, and advancing the receipt.
func (b bindings) ResetTarget(ctx context.Context, epoch authority.Epoch, parent string, entry map[string]any) error {
	child, ok := bindingText(entry["session_id"])
	if !ok || child == "" {
		return fault.Refuse(fault.ReasonInvalidParams, "entry.session_id", "entry must specify session_id")
	}
	if _, err := authority.StoredObject(entry); err != nil {
		return err
	}
	var logical string
	err := b.s.write(ctx, func(tx *sql.Tx) error {
		if err := b.s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		var chat, reason string
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(chat_id, ''), COALESCE(end_reason, '') FROM sessions WHERE id = ?`, parent).Scan(&chat, &reason)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fault.Refuse(fault.ReasonAdmissionConflict, "session_id", "session not found")
		case err != nil:
			return err
		case reason == sessions.EndCompression:
			return fault.Refuse(fault.ReasonAdmissionConflict, "session_id", "session ended by compression")
		}
		receipt, found, err := fullReceipt(ctx, tx, chat)
		switch {
		case err != nil:
			return err
		case !found:
			return fault.Refuse(fault.ReasonStorageUnavailable, "session_id", "local conversation creation receipt is missing")
		}
		logical = receipt.Session
		tip, err := validTip(ctx, tx, receipt)
		switch {
		case err != nil:
			return err
		case tip != parent:
			return fault.Refuse(fault.ReasonAdmissionConflict, "session_id", "conversation has already advanced past this session")
		}
		ids := slices.Compact([]string{logical, parent})
		if err := requireNotExecuting(ctx, tx, ids...); err != nil {
			return err
		}
		for _, id := range ids {
			if err := b.s.check(ctx, tx, id, false); err != nil {
				return err
			}
		}
		_, err = b.s.publishReset(ctx, tx, receipt, parent, child, entry)
		return err
	})
	if err != nil {
		return typed(err, parent)
	}
	b.s.changed(slices.Compact([]string{logical, parent, child})...)
	// Update registry listeners since this process now owns child and released parent.
	b.s.registry.Owning()
	return nil
}

// idleProbe checks for pending/running admissions or worker executions preventing an idle close.
const idleProbe = `SELECT 1 FROM admissions WHERE session_id = ? AND status IN ('queued', 'started', 'unknown')
	UNION ALL SELECT 1 FROM worker_executions WHERE session_id IN (?, ?) AND status IN ('registered', 'running', 'unknown') LIMIT 1`

// EndIdle closes target with reason if session has no pending admissions and neither session nor target has live worker executions.
func (b bindings) EndIdle(ctx context.Context, epoch authority.Epoch, session, target, reason string) (int, error) {
	var ended bool
	err := b.s.write(ctx, func(tx *sql.Tx) error {
		ended = false
		if err := b.s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		var one int
		err := tx.QueryRowContext(ctx, idleProbe, session, session, target).Scan(&one)
		switch {
		case err == nil:
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		switch err := b.s.check(ctx, tx, target, false); {
		case errors.Is(err, sessions.ErrNotFound):
			return nil
		case err != nil:
			return err
		}
		ended, err = endSession(ctx, tx, target, reason)
		return err
	})
	if err != nil {
		return 0, typed(err, target)
	}
	if !ended {
		return 0, nil
	}
	b.s.changed(target)
	return 1, nil
}

// HasHistory reports whether session has any messages, ledger admissions, worker executions, or child sessions.
func (b bindings) HasHistory(ctx context.Context, session string) (bool, error) {
	db, done, err := b.s.read(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	var one int
	err = db.QueryRowContext(ctx, `SELECT 1 FROM messages WHERE session_id = ?1 UNION ALL SELECT 1 FROM admissions WHERE session_id = ?1
		UNION ALL SELECT 1 FROM worker_executions WHERE session_id = ?1 UNION ALL SELECT 1 FROM sessions WHERE parent_session_id = ?1 LIMIT 1`,
		session).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// Receipt returns the stored creation receipt for session, refusing with storage_unavailable if missing or corrupt.
func (b bindings) Receipt(ctx context.Context, session string) (authority.Binding, error) {
	db, done, err := b.s.read(ctx)
	if err != nil {
		return authority.Binding{}, err
	}
	defer done()
	receipt, found, err := fullReceipt(ctx, db, session)
	switch {
	case err != nil:
		return authority.Binding{}, err
	case !found:
		return authority.Binding{}, fault.Refuse(fault.ReasonStorageUnavailable, "session_id", "session has no creation receipt")
	}
	return receipt, nil
}

// LocalIDs returns all session IDs with creation receipts in lexical order.
func (b bindings) LocalIDs(ctx context.Context) ([]string, error) {
	db, done, err := b.s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT session_id FROM session_receipts ORDER BY session_id`)
	if err != nil {
		return nil, err
	}
	return collect(rows)
}

// Lineages returns stored non-null receipt lineages, skipping non-array JSON and non-string entries.
func (b bindings) Lineages(ctx context.Context) ([]authority.Lineage, error) {
	db, done, err := b.s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT session_id, lineage_json FROM session_receipts WHERE lineage_json IS NOT NULL ORDER BY session_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []authority.Lineage
	for rows.Next() {
		var owner, stored string
		if err := rows.Scan(&owner, &stored); err != nil {
			return nil, err
		}
		decoded, err := jsonx.DecodeLoose([]byte(stored))
		items, ok := decoded.([]any)
		if err != nil || !ok {
			continue
		}
		found := authority.Lineage{Owner: owner, Segments: []string{}}
		for _, item := range items {
			if text, ok := bindingText(item); ok {
				found.Segments = append(found.Segments, text)
			}
		}
		out = append(out, found)
	}
	return out, rows.Err()
}

// Marks reads receipt existence, adoption status, and optional lineage owner for lineageOf in one transaction.
func (b bindings) Marks(ctx context.Context, session, lineageOf string) (authority.Marks, error) {
	db, done, err := b.s.read(ctx)
	if err != nil {
		return authority.Marks{}, err
	}
	defer done()
	var marks authority.Marks
	var one int
	switch err := db.QueryRowContext(ctx, `SELECT 1 FROM session_receipts WHERE session_id = ?`, session).Scan(&one); {
	case err == nil:
		marks.Receipt = true
	case !errors.Is(err, sql.ErrNoRows):
		return authority.Marks{}, err
	}
	if marks.Adopted, err = adoptedBound(ctx, db, session); err != nil {
		return authority.Marks{}, err
	}
	if lineageOf != "" && (marks.Receipt || marks.Adopted) {
		if marks.Owner, err = receiptOwner(ctx, db, lineageOf); err != nil {
			return authority.Marks{}, err
		}
	}
	return marks, nil
}

// LineageOwner resolves the creation session ID owning session via its chat_id, returning session unchanged if unowned.
func (b bindings) LineageOwner(ctx context.Context, session string) (string, error) {
	db, done, err := b.s.read(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	return receiptOwner(ctx, db, session)
}

// ConversationIDs returns the creation ID and ordered unique lineage segment IDs for session, or [session] if unreceipted.
func (b bindings) ConversationIDs(ctx context.Context, session string) ([]string, error) {
	db, done, err := b.s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return conversationRows(ctx, db, session)
}

// ValidateLineage validates receipt against current store rows and returns its tip session ID.
func (b bindings) ValidateLineage(ctx context.Context, receipt authority.Binding) (string, error) {
	db, done, err := b.s.read(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	return validTip(ctx, db, receipt)
}

// CompressionAdoptable reports whether receipt has adoptable compression continuations without mutating the store.
func (b bindings) CompressionAdoptable(ctx context.Context, receipt authority.Binding) (bool, error) {
	db, done, err := b.s.read(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	_, _, adoptable, err := adoptableSteps(ctx, db, receipt)
	return adoptable, err
}

// Restorable returns receipt updated with any adoptable compression steps after validating it read-only.
func (b bindings) Restorable(ctx context.Context, receipt authority.Binding) (authority.Binding, error) {
	db, done, err := b.s.read(ctx)
	if err != nil {
		return authority.Binding{}, err
	}
	defer done()
	steps, _, adoptable, err := adoptableSteps(ctx, db, receipt)
	if err != nil {
		return authority.Binding{}, err
	}
	if adoptable {
		receipt = withSteps(receipt, steps)
	}
	if _, err := validTip(ctx, db, receipt); err != nil {
		return authority.Binding{}, err
	}
	return receipt, nil
}

// AdoptionScan lists local-surface candidate sessions and existing creation/adoption bindings in one read.
func (b bindings) AdoptionScan(ctx context.Context) (authority.Adoptable, error) {
	db, done, err := b.s.read(ctx)
	if err != nil {
		return authority.Adoptable{}, err
	}
	defer done()
	labels := authority.LocalSources()
	rows, err := db.QueryContext(ctx, `SELECT id FROM sessions WHERE surface IN (`+marks(len(labels))+`) ORDER BY started_at, id`,
		strings2any(labels)...)
	if err != nil {
		return authority.Adoptable{}, err
	}
	ids, err := collect(rows)
	if err != nil {
		return authority.Adoptable{}, err
	}
	rows, err = db.QueryContext(ctx, `SELECT session_id FROM session_receipts UNION SELECT substr(key, ?) FROM state_meta WHERE key GLOB ?`,
		len(adoptedPrefix)+1, adoptedPrefix+"*")
	if err != nil {
		return authority.Adoptable{}, err
	}
	bound, err := collect(rows)
	if err != nil {
		return authority.Adoptable{}, err
	}
	out := authority.Adoptable{IDs: ids, Bound: map[string]bool{}}
	for _, id := range bound {
		out.Bound[id] = true
	}
	return out, nil
}

// HandoffHead returns the receipt owner (or "" if unbound) and compression tip session ID for a /handoff target.
func (b bindings) HandoffHead(ctx context.Context, session string) (string, string, error) {
	db, done, err := b.s.read(ctx)
	if err != nil {
		return "", "", err
	}
	defer done()
	owner, err := receiptOwner(ctx, db, session)
	if err != nil {
		return "", "", err
	}
	var target string
	err = db.QueryRowContext(ctx, `SELECT target_id FROM session_receipts WHERE session_id = ?`, owner).Scan(&target)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", "", err
	}
	head, err := tipOn(ctx, db, cmp.Or(target, session))
	if err != nil {
		return "", "", err
	}
	if target == "" {
		return "", head, nil
	}
	return owner, head, nil
}

// bootReceipts selects receipt IDs requiring restoration on boot (open, missing, or compression-ended target, active admission, or
// stored close state). Uses idx_receipts_target without deserializing receipt policy JSON.
const bootReceipts = `SELECT r.session_id FROM session_receipts r LEFT JOIN sessions s ON s.id = r.target_id
	WHERE s.ended_at IS NULL OR s.end_reason = ?
	OR EXISTS (SELECT 1 FROM admissions a WHERE a.session_id = r.session_id AND a.status IN ('queued', 'started', 'unknown'))
	OR EXISTS (SELECT 1 FROM state_meta c WHERE c.key = ? || r.session_id)`

// BootIDs returns the creation IDs matched by bootReceipts in one read.
func (b bindings) BootIDs(ctx context.Context) ([]string, error) {
	db, done, err := b.s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, bootReceipts, sessions.EndCompression, closePrefix)
	if err != nil {
		return nil, err
	}
	return collect(rows)
}
