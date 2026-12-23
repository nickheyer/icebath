package sessions

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Session receipt-stream operations for session metadata, transcript appends, usage, turn leases, and finish.
// Each runs inside the receipt transaction after stream fences and replay checks, never commits directly, and rolls back on refusal.

// sessionOps returns session-family operations keyed by workers.SessionOperations, workers.ExecutionOperations, and workers.OpFinish.
// workers.OpTurnCleanup belongs to compressionOps.
func (s *store) sessionOps() map[string]operation {
	return map[string]operation{
		workers.OpTitle:             s.workerTitle,
		workers.OpTitleSource:       s.workerTitleSource,
		workers.OpNextTitle:         workerNextTitle,
		workers.OpActivity:          workerActivity,
		workers.OpActivityClear:     workerActivityClear,
		workers.OpBillingRoute:      workerBillingRoute,
		workers.OpAPIContent:        workerAPIContent,
		workers.OpMessageAPIContent: workerMessageAPIContent,
		workers.OpUserContent:       workerUserContent,
		workers.OpCreate:            workerCreate,
		workers.OpEnd:               workerEnd,
		workers.OpLifecycle:         workerLifecycle,
		workers.OpPrompt:            workerPrompt,
		workers.OpSidecars:          workerSidecars,
		workers.OpTools:             workerTools,
		workers.OpTailRole:          workerTailRole,
		workers.OpRowRole:           workerRowRole,
		workers.OpTranscriptAppend:  s.workerAppend,
		workers.OpMainUsage:         workerUsage,
		workers.OpAuxUsage:          workerAuxUsage,
		workers.OpTurnAcquire:       s.workerTurn(false),
		workers.OpTurnRenew:         s.workerTurn(true),
		workers.OpFinish:            finishExecution,
	}
}

// workerTitle handles session.title ({"title", "source"}, source in derived|llm|user). Title conflicts, oversized sanitized titles,
// locked bot chats, or active foreign sessions return TitleUnavailable with the original title so session.next_title can number it.
func (s *store) workerTitle(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"title", "source"}); err != nil {
		return nil, err
	}
	source, err := titleSourceOf(payload.Value("source"))
	if err != nil {
		return nil, err
	}
	sent, err := optionalText("title", payload.Value("title"))
	if err != nil {
		return nil, err
	}
	title := textOr(sent)
	if _, err := sessions.SanitizeTitle(title); err != nil {
		return workers.TitleUnavailable(title), nil
	}
	before, err := totalChanges(ctx, tx)
	if err != nil {
		return nil, err
	}
	if _, err := s.setTitle(ctx, tx, session, title, source); err != nil {
		if errors.As(err, new(*sessions.TitleConflict)) || errors.As(err, new(*sessions.BotChatLocked)) || errors.As(err, new(*sessions.Elsewhere)) {
			return workers.TitleUnavailable(title), nil
		}
		return nil, err
	}
	after, err := totalChanges(ctx, tx)
	if err != nil {
		return nil, err
	}
	return workers.TitleResult{Value: after != before}, nil
}

// titleSourceOf parses a title source (derived, llm, or user), refusing other values with invalid_params.
func titleSourceOf(value any) (string, error) {
	source, ok := value.(string)
	if !ok || !slices.Contains([]workers.TitleSource{workers.TitleDerived, workers.TitleLLM, workers.TitleUser}, workers.TitleSource(source)) {
		return "", fault.Refuse(fault.ReasonInvalidParams, "source", "title source must be derived, llm, or user")
	}
	return source, nil
}

// workerTitleSource handles session.title_source ({"source"}), updating the title source and returning {"value": <hasTitle>}.
func (s *store) workerTitleSource(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"source"}); err != nil {
		return nil, err
	}
	source, err := titleSourceOf(payload.Value("source"))
	if err != nil {
		return nil, err
	}
	titled, _, err := s.stampTitleSource(ctx, tx, session, source)
	if err != nil {
		return nil, err
	}
	return map[string]any{"value": titled}, nil
}

// stampTitleSource updates source_title for a titled session without modifying its title, reporting whether the session has a title
// and whether source_title changed. Active foreign sessions fail with *sessions.Elsewhere. Shared by SetTitleSource and session.title_source.
func (s *store) stampTitleSource(ctx context.Context, tx *sql.Tx, id, source string) (bool, bool, error) {
	var title, current sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT title, title_source FROM sessions WHERE id = ?`, id).Scan(&title, &current)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, false, nil
	case err != nil:
		return false, false, err
	case !title.Valid:
		return false, false, nil
	}
	if err := s.check(ctx, tx, id, false); err != nil {
		return false, false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET title_source = ? WHERE id = ? AND title IS NOT NULL`, source, id); err != nil {
		return false, false, err
	}
	return true, !current.Valid || current.String != source, nil
}

// workerNextTitle handles session.next_title ({"base_title"}), returning {"value": <next available numbered title in profile>}.
// Requires base_title to match the session's current title or a previous unavailable session.title candidate for this execution.
func workerNextTitle(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"base_title"}); err != nil {
		return nil, err
	}
	base, ok := payload.Value("base_title").(string)
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "base_title", "base_title must be a string")
	}
	var title sql.NullString
	var profile string
	if err := tx.QueryRowContext(ctx, `SELECT title, profile FROM sessions WHERE id = ?`, session).Scan(&title, &profile); err != nil {
		return nil, err
	}
	if !title.Valid || title.String != base {
		// Authorize against the session's current title or prior unavailable title receipts rather than only the most recent receipt.
		var attempted int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM worker_receipts r JOIN worker_executions w ON w.execution_id = r.execution_id
			WHERE w.session_id = ? AND w.status = ? AND json_valid(r.result_json) AND json_extract(r.result_json, '$.title_candidate') = ? LIMIT 1`,
			session, string(workers.StatusRunning), base).Scan(&attempted)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fault.Refuse(fault.ReasonPermissionDenied, "base_title", "session does not own or previously attempt this title")
		}
		if err != nil {
			return nil, err
		}
	}
	next, err := nextTitle(ctx, tx, profile, base)
	if err != nil {
		return nil, err
	}
	return map[string]any{"value": next}, nil
}

// workerActivity handles session.activity ({"ts", "description", "provenance"}).
// Non-null timestamps must be valid epoch seconds (not bools); updates apply only when ts advances strictly forward.
func workerActivity(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"ts", "description", "provenance"}); err != nil {
		return nil, err
	}
	description, err := optionalText("description", payload.Value("description"))
	if err != nil {
		return nil, err
	}
	provenance, err := optionalText("provenance", payload.Value("provenance"))
	if err != nil {
		return nil, err
	}
	when := now()
	if value := payload.Value("ts"); value != nil {
		at, ok := compressionNumber(value)
		if !ok || !sessions.Trusted(at) {
			return nil, fault.Refuse(fault.ReasonInvalidParams, "ts", "activity timestamp is not a valid number of epoch seconds")
		}
		when = at
	}
	if _, err := touchActivity(ctx, tx, session, when, textOr(description), textOr(provenance)); err != nil {
		return nil, err
	}
	return map[string]any{"value": nil}, nil
}

// workerActivityClear handles session.activity_clear, clearing description and setting provenance to unknown while keeping timestamp.
func workerActivityClear(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, nil); err != nil {
		return nil, err
	}
	if _, err := clearActivity(ctx, tx, session); err != nil {
		return nil, err
	}
	return map[string]any{"value": nil}, nil
}

// workerBillingRoute handles session.billing_route ({"provider", "base_url", "billing_mode"}), replacing provider and base_url
// and updating billing_mode when non-null while preserving system_prompt.
func workerBillingRoute(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"provider", "base_url", "billing_mode"}); err != nil {
		return nil, err
	}
	route := make([]*string, 3)
	for i, key := range []string{"provider", "base_url", "billing_mode"} {
		value, err := optionalText(key, payload.Value(key))
		if err != nil {
			return nil, err
		}
		if value != nil {
			text := authority.StoredText(*value)
			value = &text
		}
		route[i] = value
	}
	if err := replaceBillingRoute(ctx, tx, session, textOr(route[0]), textOr(route[1]), route[2]); err != nil {
		return nil, err
	}
	return map[string]any{"value": nil}, nil
}

// workerAPIContent handles session.api_content ({"content", "api_content"}), setting Sent on the newest active user row when
// its stored text matches content, and returning {"value": <0|1>}.
func workerAPIContent(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"content", "api_content"}); err != nil {
		return nil, err
	}
	sent, ok := payload.Value("api_content").(string)
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "api_content", "api_content must be a string")
	}
	var changed int64
	if text, matchable := contentOf(payload.Value("content")); matchable {
		var err error
		if changed, err = setLatestSent(ctx, tx, session, text, sent); err != nil {
			return nil, err
		}
	}
	return map[string]any{"value": changed}, nil
}

// workerMessageAPIContent handles session.message_api_content ({"row_id", "content", "api_content"}), setting Sent on the specified
// active user row when its stored text matches content, and returning {"value": <0|1>}.
func workerMessageAPIContent(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"row_id", "content", "api_content"}); err != nil {
		return nil, err
	}
	sent, ok := payload.Value("api_content").(string)
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "api_content", "api_content must be a string")
	}
	row, err := rowID(payload.Value("row_id"), true)
	if err != nil {
		return nil, err
	}
	var changed int64
	if text, matchable := contentOf(payload.Value("content")); matchable {
		if changed, err = setSent(ctx, tx, session, row, text, sent); err != nil {
			return nil, err
		}
	}
	return map[string]any{"value": changed}, nil
}

// workerUserContent handles session.user_content ({"row_id", "content", "display_metadata?"}), rewriting an active user row's text
// and optionally clearing Sent and merging display_metadata, returning {"value": <0|1>}.
func workerUserContent(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"row_id", "content"}, "display_metadata"); err != nil {
		return nil, err
	}
	row, err := rowID(payload.Value("row_id"), true)
	if err != nil {
		return nil, err
	}
	text, ok := contentOf(payload.Value("content"))
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "content", "content must be a string or null")
	}
	var metadata *string
	if value, sent := payload.Get("display_metadata"); sent {
		patch := displayPatch(value)
		metadata = &patch
	}
	changed, err := rewriteUser(ctx, tx, session, row, text, metadata)
	if err != nil {
		return nil, err
	}
	return map[string]any{"value": changed}, nil
}

// contentOf normalizes payload message content to match insert text (replacing invalid UTF-8, empty string for null).
func contentOf(value any) (string, bool) {
	switch content := value.(type) {
	case nil:
		return "", true
	case string:
		return strings.ToValidUTF8(content, "�"), true
	}
	return "", false
}

// rowID extracts an integer row_id (not bool or float), requiring > 0 when positive is true.
func rowID(value any, positive bool) (int64, error) {
	id, ok := value.(int64)
	if !ok || positive && id <= 0 {
		return 0, fault.Refuse(fault.ReasonInvalidParams, "row_id", "row_id must be a valid integer row ID")
	}
	return id, nil
}

// setLatestSent updates Sent on the newest active user row matching text (storing empty strings as NULL) and returns rows modified (0 or 1).
// Shared by SetLatestSent and session.api_content.
func setLatestSent(ctx context.Context, q querier, id, text, sent string) (int64, error) {
	result, err := q.ExecContext(ctx, `UPDATE messages SET api_content = NULLIF(?, '') WHERE id = (SELECT id FROM messages WHERE session_id = ?
		AND role = 'user' AND active = 1 ORDER BY id DESC LIMIT 1) AND content IS ?`, authority.StoredText(sent), id, strings.ToValidUTF8(text, "�"))
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// setSent updates Sent on active user row message matching text (storing empty strings as NULL) and returns rows modified (0 or 1).
// Shared by SetSent and session.message_api_content.
func setSent(ctx context.Context, q querier, id string, message int64, text, sent string) (int64, error) {
	result, err := q.ExecContext(ctx, `UPDATE messages SET api_content = NULLIF(?, '') WHERE id = ? AND session_id = ? AND role = 'user'
		AND active = 1 AND content IS ?`, authority.StoredText(sent), message, id, strings.ToValidUTF8(text, "�"))
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// rewriteUser updates active user row message text within the caller transaction and returns rows modified (0 or 1).
// Non-nil metadata clears Sent (forcing replay of new text) and merges non-empty JSON keys into display_metadata (null deletes keys).
// Shared by SetUserText and session.user_content.
func rewriteUser(ctx context.Context, q querier, id string, message int64, text string, metadata *string) (int64, error) {
	text = strings.ToValidUTF8(text, "�")
	var result sql.Result
	var err error
	if metadata == nil {
		result, err = q.ExecContext(ctx, `UPDATE messages SET content = ? WHERE id = ? AND session_id = ? AND role = 'user' AND active = 1`, text,
			message, id)
	} else {
		result, err = q.ExecContext(ctx, `UPDATE messages SET content = ?, api_content = NULL, display_metadata = NULLIF(json_patch(CASE
			WHEN json_valid(display_metadata) THEN display_metadata ELSE '{}' END, COALESCE(NULLIF(?, ''), '{}')), '{}')
			WHERE id = ? AND session_id = ? AND role = 'user' AND active = 1`, text, *metadata, message, id)
	}
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// displayPatch extracts non-empty JSON object text for merging display_metadata, or empty string if none.
func displayPatch(value any) string {
	if text, ok := value.(string); ok {
		parsed, err := jsonx.DecodeLoose([]byte(text))
		if err != nil {
			return ""
		}
		value = parsed
	}
	object, ok := value.(*jsonx.Object)
	if !ok || object.Len() == 0 {
		return ""
	}
	patch, err := authority.StoredObject(object)
	if err != nil {
		return ""
	}
	return patch
}

// createFacts maps session.create identity keys to owner-controlled session columns that creates may match but never modify.
var createFacts = []struct{ key, column string }{
	{"user_id", "user_id"}, {"session_key", "session_key"}, {"chat_id", "chat_id"}, {"chat_type", "chat_type"}, {"thread_id", "thread_id"},
	{"parent_session_id", "parent_session_id"}, {"cwd", "cwd"}, {"profile_name", "profile"}, {"git_repo_root", "git_repo_root"},
	{"origin_json", "origin_json"}, {"display_name", "display_name"},
}

// workerCreate handles session.create ({"source", ...}), validating owner-reserved identity columns and filling unset model,
// system_prompt, source, and model_config settings. Returns {"value": <sessionID>}.
func workerCreate(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	optional := []string{"model", "model_config", "system_prompt"}
	columns := make([]string, len(createFacts))
	for i, fact := range createFacts {
		optional, columns[i] = append(optional, fact.key), `COALESCE(`+fact.column+`, '')`
	}
	if err := compressionKeys(payload, []string{"source"}, optional...); err != nil {
		return nil, err
	}
	stored := make([]string, len(createFacts)+1)
	dest := make([]any, len(stored))
	for i := range stored {
		dest[i] = &stored[i]
	}
	err := tx.QueryRowContext(ctx, `SELECT surface, `+strings.Join(columns, ", ")+` FROM sessions WHERE id = ?`, session).Scan(dest...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fault.Refuse(fault.ReasonPermissionDenied, "session_id", "session row does not exist; workers cannot create sessions")
	}
	if err != nil {
		return nil, err
	}
	source, ok := payload.Value("source").(string)
	if !ok || source != stored[0] {
		return nil, fault.Refuse(fault.ReasonPermissionDenied, "source", "source does not match session source")
	}
	for i, fact := range createFacts {
		value := payload.Value(fact.key)
		if value == nil {
			continue
		}
		if text, ok := value.(string); !ok || text != stored[i+1] {
			return nil, fault.Refuse(fault.ReasonPermissionDenied, fact.key, "identity field is owner-controlled and cannot be changed")
		}
	}
	model, err := optionalText("model", payload.Value("model"))
	if err != nil {
		return nil, err
	}
	prompt, err := optionalText("system_prompt", payload.Value("system_prompt"))
	if err != nil {
		return nil, err
	}
	var config map[string]any
	if value := payload.Value("model_config"); value != nil {
		object, ok := value.(*jsonx.Object)
		if !ok {
			return nil, fault.Refuse(fault.ReasonInvalidParams, "model_config", "model_config must be a JSON object")
		}
		config = make(map[string]any, object.Len())
		for _, key := range object.Keys() {
			if !slices.Contains(workers.Constructor, key) {
				return nil, fault.Refuse(fault.ReasonInvalidParams, "model_config", "model_config contains unsupported key")
			}
			config[key] = object.Value(key)
		}
	}
	if err := fillSession(ctx, tx, session, sessionFill{source: createdSurface(source), model: authority.StoredText(textOr(model)),
		prompt: authority.StoredText(textOr(prompt)), config: config, parented: payload.Value("parent_session_id") != nil}); err != nil {
		return nil, err
	}
	return map[string]any{"value": session}, nil
}

// workerEnd handles session.end ({"end_reason"}), ending the session if still open and returning {"value": null}.
func workerEnd(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"end_reason"}); err != nil {
		return nil, err
	}
	reason, ok := payload.Value("end_reason").(string)
	if !ok || reason == "" {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "end_reason", "end_reason must be a non-empty string")
	}
	if _, err := endSession(ctx, tx, session, authority.StoredText(reason)); err != nil {
		return nil, err
	}
	return map[string]any{"value": nil}, nil
}

// endSession ends the session unless already ended, bumping conversation generation on reset reasons (endAndBump).
// Shared by End and session.end.
func endSession(ctx context.Context, tx *sql.Tx, id, reason string) (bool, error) {
	return endAndBump(ctx, tx, endSQL, []any{now(), reason, id}, id, reason)
}

// workerLifecycle handles session.lifecycle, returning {"value": <workers.Lifecycle>} derived from the newest message.
func workerLifecycle(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, nil); err != nil {
		return nil, err
	}
	status, err := lifecycleOf(ctx, tx, session)
	if err != nil {
		return nil, err
	}
	return map[string]any{"value": string(status)}, nil
}

// lifecycleOf maps the newest message of any visibility to workers.Lifecycle via sessions.TurnStatus, or workers.LifecycleEmpty.
func lifecycleOf(ctx context.Context, q querier, id string) (workers.Lifecycle, error) {
	var roleText, finish string
	var calls bool
	err := q.QueryRowContext(ctx, `SELECT role, tool_calls IS NOT NULL, COALESCE(finish_reason, '') FROM messages WHERE session_id = ?
		ORDER BY id DESC LIMIT 1`, id).Scan(&roleText, &calls, &finish)
	if errors.Is(err, sql.ErrNoRows) {
		return workers.LifecycleEmpty, nil
	}
	if err != nil {
		return "", err
	}
	return workers.Lifecycle(sessions.TurnStatus(role(roleText), calls, finish)), nil
}

// workerPrompt handles session.prompt ({"system_prompt"}), deduplicating prompts by hash while preserving stored tool names.
func workerPrompt(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"system_prompt"}); err != nil {
		return nil, err
	}
	prompt, err := optionalText("system_prompt", payload.Value("system_prompt"))
	if err != nil {
		return nil, err
	}
	if err := storePrompt(ctx, tx, session, authority.StoredText(textOr(prompt)), nil); err != nil {
		return nil, err
	}
	return map[string]any{"value": nil}, nil
}

// workerSidecars handles session.sidecars ({"patch"}), merging allowed workers.Sidecars keys into model settings (null deletes keys).
func workerSidecars(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"patch"}); err != nil {
		return nil, err
	}
	object, ok := payload.Value("patch").(*jsonx.Object)
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "patch", "patch must be a JSON object")
	}
	patch := make(map[string]any, object.Len())
	for _, key := range object.Keys() {
		if !slices.Contains(workers.Sidecars, key) {
			return nil, fault.Refuse(fault.ReasonInvalidParams, "patch", "patch contains unsupported sidecar setting")
		}
		patch[key] = object.Value(key)
	}
	if err := mergeConfig(ctx, tx, session, patch); err != nil {
		return nil, err
	}
	return map[string]any{"value": nil}, nil
}

// workerTools handles session.tools ({"tool_names"}), hashing normalized tool pins into tools_hash (null clears).
func workerTools(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"tool_names"}); err != nil {
		return nil, err
	}
	pin, err := toolPin(payload.Value("tool_names"))
	if err != nil {
		return nil, err
	}
	if err := storeToolPin(ctx, tx, session, pin); err != nil {
		return nil, err
	}
	return map[string]any{"value": nil}, nil
}

// toolPin validates and serializes a tool pin using compact Python json.dumps formatting (bounded by workers.MaxPayload), returning nil for null.
func toolPin(value any) ([]byte, error) {
	refuse := func(detail string) error { return fault.Refuse(fault.ReasonInvalidParams, "tool_names", detail) }
	switch pin := value.(type) {
	case nil:
		return nil, nil
	case []any:
		for _, name := range pin {
			if text, ok := name.(string); !ok || text == "" || characters(text) > 256 {
				return nil, refuse("tool name must be a 1-256 character string")
			}
		}
	case *jsonx.Object:
		version, versioned := pin.Get("version")
		tools, listed := pin.Get("tools")
		if !versioned || !listed {
			return nil, refuse("versioned pin requires version and tools")
		}
		for _, key := range pin.Keys() {
			if key != "version" && key != "tools" && key != "delegation_backend" {
				return nil, refuse("versioned pin only accepts version, tools, and delegation_backend")
			}
		}
		if _, ok := version.(string); !ok {
			return nil, refuse("pin version must be a string")
		}
		if _, ok := tools.([]any); !ok {
			return nil, refuse("pin tools must be a list")
		}
		if backend, sent := pin.Get("delegation_backend"); sent {
			if text, ok := backend.(string); !ok || characters(text) > 64 {
				return nil, refuse("pin delegation_backend must be a string of at most 64 characters")
			}
		}
	default:
		return nil, refuse("tool_names must be null, a tool name list, or a versioned pin")
	}
	data, err := jsonx.Dumps(value, jsonx.Style{})
	if err != nil {
		return nil, refuse("tool_names could not be serialized to JSON")
	}
	if len(data) > workers.MaxPayload {
		return nil, refuse("tool_names exceeds 4 MiB limit")
	}
	return data, nil
}

// workerTailRole handles session.tail_role, returning the role of the newest non-system active message (or null).
func workerTailRole(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, nil); err != nil {
		return nil, err
	}
	found, err := tailRole(ctx, tx, session)
	if err != nil {
		return nil, err
	}
	return map[string]any{"value": nullText(found)}, nil
}

// workerRowRole handles session.row_role ({"row_id"}), returning the role of that active message in this session (or null).
func workerRowRole(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"row_id"}); err != nil {
		return nil, err
	}
	row, err := rowID(payload.Value("row_id"), false)
	if err != nil {
		return nil, err
	}
	found, err := rowRole(ctx, tx, session, row)
	if err != nil {
		return nil, err
	}
	return map[string]any{"value": nullText(found)}, nil
}

// tailRole returns the role of the newest non-system active message in the session, or empty string if none.
// Shared by store tail-role queries and session.tail_role.
func tailRole(ctx context.Context, q querier, id string) (string, error) {
	var found string
	err := q.QueryRowContext(ctx, `SELECT role FROM messages WHERE session_id = ? AND active = 1 AND role <> 'system' ORDER BY id DESC LIMIT 1`,
		id).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return found, err
}

// rowRole returns the role of active message row message in the session, or empty string if missing.
// Shared by store row-role queries and session.row_role.
func rowRole(ctx context.Context, q querier, id string, message int64) (string, error) {
	var found string
	err := q.QueryRowContext(ctx, `SELECT role FROM messages WHERE id = ? AND session_id = ? AND active = 1`, message, id).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return found, err
}

// nullText converts an empty string to nil for JSON null encoding.
func nullText(text string) any {
	if text == "" {
		return nil
	}
	return text
}

// workerAppend handles transcript.append ({"messages", "turn_lease_holder?"}) within write guards (TurnLeaseLost, CompressionClosed).
// Messages targeting existing rows repair or adopt them via mendRow with adopted fields annotated (lendRows); returns workers.AppendResult.
func (s *store) workerAppend(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"messages"}, "turn_lease_holder"); err != nil {
		return nil, err
	}
	messages, err := compressionRows(ctx, tx, session, payload.Value("messages"))
	if err != nil {
		return nil, err
	}
	var holder string
	if value := payload.Value("turn_lease_holder"); value != nil {
		if holder, err = compressionText("turn_lease_holder", value); err != nil {
			return nil, err
		}
	}
	var done []rowOutcome
	count, err := s.appendTx(ctx, tx, session, messages, appendRules{holder: holder, reasoned: true, done: &done})
	if err != nil {
		return nil, err
	}
	notes := workers.Annotations(messages)
	if err := lendRows(notes, done); err != nil {
		return nil, err
	}
	return workers.AppendResult{Count: count, Annotations: notes}, nil
}

// workerUsage handles usage.main, stamping any JSON cache clock with context_generation, applying usage counts/cost (applyUsage),
// and backfilling unset session and ancestor source fields from valid string source labels (stampSource).
func workerUsage(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	label, _ := payload.Value("source").(string)
	report := payload.Clone()
	report.Delete("source")
	delta, absolute, err := usageDelta(report, workers.UsageKeys)
	if err != nil {
		return nil, err
	}
	clock, clocked := report.Value("prompt_cache_clock").(string)
	if clocked {
		if delta.Clock, err = stampClock(ctx, tx, session, clock); err != nil {
			return nil, err
		}
	}
	if err := applyUsage(ctx, tx, session, delta, absolute); err != nil {
		return nil, err
	}
	if clocked && delta.Clock == "" {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET prompt_cache_clock = '' WHERE id = ?`, session); err != nil {
			return nil, err
		}
	}
	if err := stampSource(ctx, tx, session, createdSurface(label)); err != nil {
		return nil, err
	}
	return map[string]any{"value": nil}, nil
}

// workerAuxUsage handles usage.auxiliary, recording task-scoped attribution rows (defaulting calls to 1 when omitted).
func workerAuxUsage(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	delta, _, err := usageDelta(payload, workers.AuxUsageKeys)
	if err != nil {
		return nil, err
	}
	if delta.Task == "" {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "task", "task must be a non-empty string")
	}
	calls := int64(1)
	if _, sent := payload.Get("api_call_count"); sent {
		calls = delta.Calls
	}
	call := sessions.AuxiliaryCall{Tokens: delta.Tokens, Calls: calls, Estimated: delta.Estimated}
	if route := delta.Route; route != nil {
		call.Model, call.Provider, call.BaseURL = route.Model, route.Provider, route.BaseURL
	}
	if err := attributeAuxiliary(ctx, tx, session, delta.Task, call); err != nil {
		return nil, err
	}
	return map[string]any{"value": nil}, nil
}

// usageCounters maps usage payload keys to delta struct fields.
func usageCounters(delta *sessions.UsageDelta) map[string]*int64 {
	t := &delta.Tokens
	return map[string]*int64{"input_tokens": &t.Input, "output_tokens": &t.Output, "cache_read_tokens": &t.CacheRead,
		"cache_write_tokens": &t.CacheWrite, "reasoning_tokens": &t.Reasoning, "api_call_count": &delta.Calls}
}

// usageDelta parses and bounds-checks a usage payload against allowed keys, returning a delta and whether it is absolute.
func usageDelta(payload *jsonx.Object, allowed []string) (sessions.UsageDelta, bool, error) {
	var delta sessions.UsageDelta
	if err := compressionKeys(payload, nil, allowed...); err != nil {
		return delta, false, err
	}
	route := &sessions.BillingRoute{}
	texts := map[string]*string{"cost_status": &delta.CostStatus, "cost_source": &delta.CostSource, "pricing_version": &delta.PricingVersion,
		"model": &route.Model, "billing_provider": &route.Provider, "billing_base_url": &route.BaseURL, "billing_mode": &route.Mode,
		"task": &delta.Task}
	counters := usageCounters(&delta)
	absolute := false
	for _, key := range payload.Keys() {
		value := payload.Value(key)
		if counter, ok := counters[key]; ok {
			n, whole := compressionCount(value)
			if !whole || n > workers.UsageCountMax {
				return delta, false, fault.Refuse(fault.ReasonInvalidParams, key, "count must be an integer from 0 to 2^53")
			}
			*counter = n
			continue
		}
		switch key {
		case "estimated_cost_usd", "actual_cost_usd":
			if value == nil {
				continue
			}
			cost, ok := compressionNumber(value)
			if !ok || cost < 0 || cost > workers.UsageCostMax {
				return delta, false, fault.Refuse(fault.ReasonInvalidParams, key, "cost must be null or a number from 0 to 1e12")
			}
			if key == "estimated_cost_usd" {
				delta.Estimated = cost
			} else {
				delta.Actual = &cost
			}
		case "absolute":
			flag, ok := value.(bool)
			if !ok {
				return delta, false, fault.Refuse(fault.ReasonInvalidParams, key, "absolute must be a boolean")
			}
			absolute = flag
		default:
			if value == nil {
				continue
			}
			text, ok := value.(string)
			if !ok || characters(text) > workers.UsageTextMax {
				return delta, false, fault.Refuse(fault.ReasonInvalidParams, key, "value must be null or text of at most 4096 characters")
			}
			if target, kept := texts[key]; kept {
				*target = authority.StoredText(text)
				route.HasModel = route.HasModel || key == "model"
			}
		}
	}
	delta.Route = route
	return delta, absolute, nil
}

// characters counts runes matching Python string length (counting 3-byte lone surrogates and invalid UTF-8 bytes as 1 character each).
func characters(text string) int {
	n := 0
	for i := 0; i < len(text); n++ {
		r, size := utf8.DecodeRuneInString(text[i:])
		if r == utf8.RuneError && size == 1 && len(text)-i >= 3 && text[i] == 0xED && text[i+1] >= 0xA0 && text[i+1] <= 0xBF &&
			text[i+2] >= 0x80 && text[i+2] <= 0xBF {
			size = 3
		}
		i += size
	}
	return n
}

// workerTurn handles turn.acquire and turn.renew ({"holder", "ttl_seconds"}), returning {"value": <bool>}.
// Acquire claims free, expired, or dead-holder leases; renew extends only an existing lease held by holder.
func (s *store) workerTurn(renew bool) operation {
	return func(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
		if err := compressionKeys(payload, []string{"holder", "ttl_seconds"}); err != nil {
			return nil, err
		}
		holder, err := compressionText("holder", payload.Value("holder"))
		if err != nil {
			return nil, err
		}
		ttl, err := compressionLease("ttl_seconds", payload.Value("ttl_seconds"))
		if err != nil {
			return nil, err
		}
		var conversation string
		if err := tx.QueryRowContext(ctx, `SELECT `+leaseKey, session, session).Scan(&conversation); err != nil {
			return nil, err
		}
		at := now()
		if renew {
			moved, err := anyChanged(tx.ExecContext(ctx, `UPDATE session_turn_leases SET expires_at = ? WHERE conversation_id = ? AND holder = ?`,
				at+ttl, conversation, holder))
			if err != nil {
				return nil, err
			}
			return map[string]any{"value": moved}, nil
		}
		judge := s.judge()
		claim, err := claimLease(ctx, tx, "session_turn_leases", "conversation_id", conversation, holder, at, at+ttl,
			func(held string, until float64) bool { return leaseExpired(until, at) || judge.dead(held) })
		if err != nil {
			return nil, err
		}
		return map[string]any{"value": claim.won}, nil
	}
}

// textOr returns *p or "" when p is nil.
func textOr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
