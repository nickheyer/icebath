package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// The creation receipts of local sessions, over session_receipts and session_receipt_segments: the reservation of a session's row, route
// and frozen policy in one write, the receipt reads, the move of a receipt to the continuation a reset or a summary made, the adoption
// of compression steps a writer without the receipt published, the local /new reset and the idle end. The adoption arm of a reservation
// is in adopted.go and the lineage rule in lineage_root.go

// Reserve reserves the session row, the route and the receipt of a local session in one write, in the order the contract gives
func (b bindings) Reserve(ctx context.Context, epoch authority.Epoch, binding authority.NewBinding, request map[string]any,
	owner *authority.OwnerRule) (authority.Reserved, error) {
	if err := binding.Validate(); err != nil {
		return authority.Reserved{}, err
	}
	client := request
	if client == nil {
		if env, present := binding.Policy["client_env_json"]; present && jsonx.KindOf(env) != jsonx.KindNone {
			return authority.Reserved{}, fault.Refuse(fault.ReasonInvalidParams, "client_request",
				"the frozen client environment needs the retry's own client_env")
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
				return fault.Refuse(fault.ReasonInvalidParams, "request_id", "a resumed request id must carry the same frozen request")
			}
			out = authority.Reserved{Binding: saved}
			return nil
		}
		// A deleted session's receipt was retired with its transcript, so a create or schedule retry never brings the row back under
		// the same id, which would send its prompt again
		retired, err := retiredIn(ctx, tx, session)
		switch {
		case err != nil:
			return err
		case retired:
			return fault.Refuse(fault.ReasonNotFound, "session_id", "the session with this id was deleted")
		}
		var one int
		if binding.Adopted == "" {
			switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, session).Scan(&one); {
			case err == nil:
				return fault.Refuse(fault.ReasonStorageUnavailable, "session_id", "a session with this id exists without a receipt")
			case !errors.Is(err, sql.ErrNoRows):
				return err
			}
		}
		switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM gateway_routing WHERE scope = '' AND session_key = ?`, binding.Route).Scan(&one); {
		case err == nil:
			return fault.Refuse(fault.ReasonAdmissionConflict, "route", "another session holds this route")
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if binding.Adopted != "" {
			if err := b.s.bindAdopted(ctx, tx, binding, origin, owner); err != nil {
				return err
			}
		}
		// The chat id is bound where the row is written, as upstream's insert binds it, so the epoch, a replay, a deleted id, a held route
		// and the adoption arm all answer before a chat id the store can't keep
		chat, ok := chatValue(originChat["chat_id"])
		if !ok {
			return fault.Refuse(fault.ReasonInvalidParams, "entry.origin.chat_id",
				"the chat id must be text or a number that the store can keep as text")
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

// reserved returns the receipt a reservation stores for the binding, read back from its stored form, so the receipt that Reserve returns
// is the one a later read finds. An entry or a policy that does not encode as canonical JSON is invalid_params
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
			return authority.Binding{}, fault.Refuse(fault.ReasonInvalidParams, key, "the value does not encode as JSON")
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
		return authority.Binding{}, fault.Refuse(fault.ReasonInvalidParams, "receipt", "the receipt does not read back as a receipt")
	}
	return receipt, nil
}

// sameCreate reports whether the stored receipt replays for a reservation of the receipt: the same profile, sender, request id, session
// and route, and the same create retry, judged by the frozen request, client environment and rules the stored policy keeps. The frozen
// texts are read in the order upstream's same_create_retry reads them: the request first, and only for the same request, a frozen client
// environment and a client_env the retry sent, the rules, then the sent environment and last the frozen environment. A frozen text that
// does not read is storage_unavailable, and so is a frozen value that is neither text nor null once it is read
func sameCreate(saved, receipt authority.Binding, client map[string]any) (bool, error) {
	if saved.Profile != receipt.Profile || saved.Principal != receipt.Principal || saved.Request != receipt.Request ||
		saved.Session != receipt.Session || saved.Route != receipt.Route {
		return false, nil
	}
	request, ok := bindingText(saved.Policy["request_json"])
	if !ok {
		return false, fault.Refuse(fault.ReasonStorageUnavailable, "request_json", "the stored policy keeps no create request")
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
				"the stored policy keeps the rules as neither text nor null")
		}
		frozen.Rules = &text
	}
	if text, ok := bindingText(env); ok {
		frozen.Env = &text
		return sessions.SameClientEnv(frozen, client)
	}
	// A frozen environment that is neither text nor null is read only after the rules and the sent environment were judged, so a retry
	// whose rules or environment do not read is a different request first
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
		"the stored policy keeps the client environment as neither text nor null")
}

// rowCwd returns the folder the row of a reserved session records: the row_cwd the create request sent, where an empty one is none, and
// otherwise the cwd of the policy. It is row metadata only, and the frozen cwd stays where the session's tools run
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

// rowProject returns the project the row of a reserved session is filed under: the project_id the create request sent when it is text
// that is not blank, and none otherwise
func rowProject(policy map[string]any) any {
	value, _ := requestValue(policy, "project_id")
	if text, ok := bindingText(value); ok && jsonx.PyStrip(text) != "" {
		return text
	}
	return nil
}

// requestValue returns the value under key in the create request the policy froze, read from its request_json, and false when the
// request does not decode to an object or has no such key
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

// textOrNull returns v as text when Python reads v as a str, and nil, which the store keeps as NULL, for every other value
func textOrNull(v any) any {
	if text, ok := bindingText(v); ok {
		return text
	}
	return nil
}

// chatValue returns the chat id of an origin in the form the store binds it, which the column keeps as text: text as it is, a bool or
// an int that fits 64 bits as an integer and a finite float as a float. Any other value is one the store can't bind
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

// listOf returns the ids as a JSON list
func listOf(ids []string) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}

// fullReceipt returns the stored creation receipt of the local conversation with the creation id, whole: its identity, its routing
// entry, its frozen policy, its lineage, where a receipt that stores none reads as the creation id alone, and Adopted when an adoption
// binding is stored under the id. It returns false when the id holds no receipt, and refuses a stored receipt that does not read as
// storage_unavailable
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
			return authority.Binding{}, false, fault.Refuse(fault.ReasonStorageUnavailable, key+"_json", "the stored receipt does not read as JSON")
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

// writeReceipt stores the receipt: a new row when insert is set, else its target, entry, policy and lineage in place. withLineage stores
// the lineage, and without it the receipt stores none and reads as its creation id alone. The segments of a stored lineage are listed in
// session_receipt_segments in order, and a segment that another receipt lists is storage_unavailable, because one session belongs to one
// local conversation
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
			return fault.Refuse(fault.ReasonStorageUnavailable, "lineage", "another local conversation lists session "+segment)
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

// untrackedSteps returns every compression step past the tip, in order, and false when the chain leads back into the lineage or into
// itself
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

// adoptableSteps returns the compression steps that a writer which kept no receipt published past the receipt's tip, with the routing
// entry of the receipt's route, and false when none can be adopted: there is no step, the chain leads back into itself, a step does not
// carry the receipt's route, creation id and sender, or the route no longer targets the tip. A routing entry that does not read is
// storage_unavailable, as routedEntry gives it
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
	routed, held, err := routedEntry(ctx, q, receipt.Route, tip)
	if err != nil || !held {
		return nil, nil, false, err
	}
	return steps, routed, true, nil
}

// withSteps returns the receipt as an adoption of the steps commits it: the steps appended to its lineage and its entry moved to the last
func withSteps(receipt authority.Binding, steps []string) authority.Binding {
	moved := receipt
	moved.Entry = maps.Clone(receipt.Entry)
	moved.Entry["session_id"] = steps[len(steps)-1]
	moved.Lineage = append(slices.Clone(receipt.Lineage), steps...)
	return moved
}

// routedEntry returns the routing entry of the route while it still targets the tip, and false when the route has no entry, its entry is
// null or its entry names another session. An entry that does not read as JSON, that is neither an object nor null, or that names no
// session is storage_unavailable, because the store holds the entries it wrote and a broken one is no answer about the tip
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
		return nil, false, fault.Refuse(fault.ReasonStorageUnavailable, "entry_json", "the routing entry of the route does not read as JSON")
	}
	if decoded == nil {
		return nil, false, nil
	}
	object, ok := decoded.(*jsonx.Object)
	if !ok {
		return nil, false, fault.Refuse(fault.ReasonStorageUnavailable, "entry_json", "the routing entry of the route is not an object")
	}
	named, found := object.Get("session_id")
	switch {
	case !found:
		return nil, false, fault.Refuse(fault.ReasonStorageUnavailable, "entry_json", "the routing entry of the route names no session")
	case !jsonx.Equal(named, tip):
		return nil, false, nil
	}
	entry := make(map[string]any, object.Len())
	for _, key := range object.Keys() {
		entry[key], _ = object.Get(key)
	}
	return entry, true, nil
}

// commitTarget stores the receipt that moved to a new target, with its lineage, in the caller's write: the routing entry of its route
// takes routed, and the revision of its creation id moves forward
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

// advanceReceipt moves the receipt of the local conversation that the parent belongs to forward to the child, in the caller's write that
// published the child: a reset continuation or a summary's continuation of the receipt's current target, which the caller ended before
// with session_reset or compression. The parent's chat id names the creation id. A parent without one, and a creation id without a
// receipt that no local identity or adoption binding claims, move nothing; a receipt that does not name the parent as its target with
// the parent's route and user is storage_unavailable, a routing entry that does not read is storage_unavailable, and a route that no
// longer targets the parent is admission_conflict. The child's entry is entry, or the route's entry when entry is empty, with the child
// as its session, and the receipt and the route both take it. The moved receipt is validated before it is stored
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
			return fault.Refuse(fault.ReasonStorageUnavailable, "session_id", "the local conversation of this session lost its receipt")
		}
		return nil
	}
	if receipt.Session != logical || receipt.Target() != parent || string(receipt.Principal) != user || receipt.Route != key {
		return fault.Refuse(fault.ReasonStorageUnavailable, "receipt", "the receipt of the local conversation does not name this session")
	}
	routed, held, err := routedEntry(ctx, tx, receipt.Route, parent)
	switch {
	case err != nil:
		return err
	case !held:
		return fault.Refuse(fault.ReasonAdmissionConflict, "route", "the route of the local conversation no longer targets this session")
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

// sameReceipt reports whether two receipts are equal field by field, with the entry and the policy compared as Python compares them
func sameReceipt(a, b authority.Binding) bool {
	return a.Profile == b.Profile && a.Principal == b.Principal && a.Request == b.Request && a.Session == b.Session && a.Route == b.Route &&
		a.Adopted == b.Adopted && slices.Equal(a.Lineage, b.Lineage) && jsonx.Equal(a.Entry, b.Entry) && jsonx.Equal(a.Policy, b.Policy)
}

// AdoptCompression records, once, the compression steps that a writer which kept no receipt published past the receipt's tip: they are
// appended to the lineage, the receipt moves to the last of them, and the routing entry of its route keeps what the route holds with
// the last step as its session, in one write. Nothing happens when the stored receipt is missing, does not read or is no longer
// expected, or no step can be adopted, and a routing entry of the route that does not read refuses the write as storage_unavailable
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

// isRefusal reports whether err is a refusal, which a step returns for a stored record that does not read
func isRefusal(err error) bool {
	var refusal *fault.Refusal
	return errors.As(err, &refusal)
}

// ResetTarget is a local /new in one write: after the checks of the contract, publishReset (publish.go), the publication the reset
// command shares, makes the child named by the entry from the parent with the policy's source, model and cwd, ends the parent as a
// reset, moves the receipt and its routing entry to the child and moves the creation id's turn generation forward
func (b bindings) ResetTarget(ctx context.Context, epoch authority.Epoch, parent string, entry map[string]any) error {
	child, ok := bindingText(entry["session_id"])
	if !ok || child == "" {
		return fault.Refuse(fault.ReasonInvalidParams, "entry.session_id", "the entry must name the new session by its id")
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
			return fault.Refuse(fault.ReasonAdmissionConflict, "session_id", "no session has this id")
		case err != nil:
			return err
		case reason == sessions.EndCompression:
			return fault.Refuse(fault.ReasonAdmissionConflict, "session_id", "a summary continued this session in another")
		}
		receipt, found, err := fullReceipt(ctx, tx, chat)
		switch {
		case err != nil:
			return err
		case !found:
			return fault.Refuse(fault.ReasonStorageUnavailable, "session_id", "the local conversation of this session has no receipt")
		}
		logical = receipt.Session
		tip, err := validTip(ctx, tx, receipt)
		switch {
		case err != nil:
			return err
		case tip != parent:
			return fault.Refuse(fault.ReasonAdmissionConflict, "session_id", "the local conversation moved past this session")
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
	// This process runs the child, and the parent it reset has no owner
	b.s.registry.Owning()
	return nil
}

// idleProbe finds the live work that keeps a local conversation open, given the creation id, then the creation id and the target: a
// queued, started or unknown input of the creation id, or a registered, running or unknown worker execution of either id. Each arm reads
// the session and status index of its table, so a session with a long finished history is probed in a few steps
const idleProbe = `SELECT 1 FROM admissions WHERE session_id = ? AND status IN ('queued', 'started', 'unknown')
	UNION ALL SELECT 1 FROM worker_executions WHERE session_id IN (?, ?) AND status IN ('registered', 'running', 'unknown') LIMIT 1`

// EndIdle stamps the end on the open target only while the creation id has no queued, started or unknown input and neither id has a
// live worker execution, in one write, and returns the rows it stamped. An input committed first keeps the row open, and one committed
// after reopens it when it runs. The reason is stamped as the caller gives it, such as the reason a viewer closed with, and only a
// reason that starts the chat over moves its conversation generation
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

// HasHistory reports whether the session has a message, an input on the ledger, a worker execution or a child session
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

// Receipt returns the stored creation receipt of the session. No receipt, and one that does not read, is storage_unavailable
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
		return authority.Binding{}, fault.Refuse(fault.ReasonStorageUnavailable, "session_id", "the session has no creation receipt")
	}
	return receipt, nil
}

// LocalIDs returns every id that holds a creation receipt, in the order of the ids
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

// Lineages returns the owner and the lineage of every receipt that stores a lineage. A lineage that does not read as a list is skipped,
// and an item of it that is not text is dropped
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

// Marks reads whether a creation receipt and an adoption binding exist for the session, and the lineage owner of lineageOf when it is
// not empty and either exists, in one read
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

// LineageOwner returns the creation id whose receipt lineage holds the session, found by the chat id of its row, and the session itself
// when no receipt holds it
func (b bindings) LineageOwner(ctx context.Context, session string) (string, error) {
	db, done, err := b.s.read(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	return receiptOwner(ctx, db, session)
}

// ConversationIDs returns every row of the local conversation the session belongs to: its creation id first, then each segment of the
// receipt's lineage, without repeats, and the session alone when no receipt lineage holds it
func (b bindings) ConversationIDs(ctx context.Context, session string) ([]string, error) {
	db, done, err := b.s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return conversationRows(ctx, db, session)
}

// ValidateLineage validates the passed receipt against the rows and returns its tip, in one read
func (b bindings) ValidateLineage(ctx context.Context, receipt authority.Binding) (string, error) {
	db, done, err := b.s.read(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	return validTip(ctx, db, receipt)
}

// CompressionAdoptable reports whether AdoptCompression would adopt steps for the receipt, in one read, and refuses as AdoptCompression
// refuses a routing entry that does not read
func (b bindings) CompressionAdoptable(ctx context.Context, receipt authority.Binding) (bool, error) {
	db, done, err := b.s.read(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	_, _, adoptable, err := adoptableSteps(ctx, db, receipt)
	return adoptable, err
}

// Restorable returns the receipt as a restore would commit it, with any adoptable compression steps applied, validated, in one read that
// writes nothing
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

// AdoptionScan reads the sessions a native resume may adopt, every row with a label in LocalSources by start time and then by id, and the
// ids that already hold a creation receipt or an adoption binding, in one read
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

// HandoffHead returns the local owner and the head row that a /handoff of the session moves, in one read: the lineage owner and the
// compression tip of its receipt's current target when the receipt names one, and otherwise no owner and the compression tip of the
// session. A missing row answers no owner and the session itself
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

// bootReceipts selects the receipts that boot restores, given the compression end reason and closePrefix: the receipt's target row is
// open, missing or ended by compression, or its creation id has a queued, started or unknown input or a stored viewer close. It reads only
// the creation id and the target of each receipt, which idx_receipts_target holds, so the scan never reads a receipt's frozen settings
const bootReceipts = `SELECT r.session_id FROM session_receipts r LEFT JOIN sessions s ON s.id = r.target_id
	WHERE s.ended_at IS NULL OR s.end_reason = ?
	OR EXISTS (SELECT 1 FROM admissions a WHERE a.session_id = r.session_id AND a.status IN ('queued', 'started', 'unknown'))
	OR EXISTS (SELECT 1 FROM state_meta c WHERE c.key = ? || r.session_id)`

// BootIDs returns the ids of the receipts that boot restores, in one read: the receipt's target row is open, missing or ended by
// compression, or its creation id has a queued, started or unknown input or a stored viewer close. An ended session keeps its receipt
// and stays resumable, and its first use restores it, so the live registry does not grow with every session ever opened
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
