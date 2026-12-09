package sessions

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// The operations below are the session family of the receipt stream: the writes and reads an execution makes on the session row and the
// transcript of its session, its usage, its turn lease and its finish. Each runs inside the receipt transaction of receipt (receipts.go)
// on the session the write addresses, after the fences and the replay, so a payload check refuses only once the fences passed. Each reads
// and writes through the transaction it is given and never commits, and each refusal rolls the attempt back and leaves the sequence free.
// Each operation runs the transaction body of the store's own verb for the same change, so a worker and the process that owns the session
// change a session by one rule

// sessionOps returns the operations of the session family, keyed by the names of workers.SessionOperations, by the usage and turn lease
// operations of workers.ExecutionOperations, and by workers.OpFinish, whose operation finishExecution (receipts.go) is. workers.OpTurnCleanup
// belongs to the compression family (compressionOps)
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

// workerTitle is the operation session.title: the payload is {"title", "source"}, a title that is null or text and a source of
// workers.TitleDerived, workers.TitleLLM or workers.TitleUser, else invalid_params. The title body of SetTitle (setTitle) writes the title
// under the precedence of its source, a null or empty title clearing it, and the operation answers workers.TitleResult with Value set when
// that body wrote. A title the store refuses, too long once sanitized, held by another session of the profile, the new name of a bot's Bot
// Session, or held by a session another live process runs, is no error: the receipt records workers.TitleUnavailable with the title as
// sent, which lets session.next_title number it later, and the exact resend replays that answer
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

// titleSourceOf returns the title source a payload sent: workers.TitleDerived, workers.TitleLLM or workers.TitleUser, and an
// invalid_params refusal for any other value
func titleSourceOf(value any) (string, error) {
	source, ok := value.(string)
	if !ok || !slices.Contains([]workers.TitleSource{workers.TitleDerived, workers.TitleLLM, workers.TitleUser}, workers.TitleSource(source)) {
		return "", fault.Refuse(fault.ReasonInvalidParams, "source", "the title source is not derived, llm or user")
	}
	return source, nil
}

// workerTitleSource is the operation session.title_source: the payload is {"source"}, a title source as session.title takes it. The body
// of SetTitleSource (stampTitleSource) rewrites who set the title of a titled session, and the operation answers {"value": <whether the
// session has a title>}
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

// stampTitleSource rewrites who set the title of the session in the caller's write and leaves the title as it is, so a title carried to
// another session keeps the authority it had. It reports whether the session has a title and whether the write changed the source: a
// session without a title, and a session the store does not have, write nothing, and the source the title has already is written again,
// which a receipt counts as the row the store matched, while the report says the write changed nothing. A titled session another live
// process runs is refused with *sessions.Elsewhere. The store's own SetTitleSource and the receipt
// operation session.title_source share it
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

// workerNextTitle is the operation session.next_title: the payload is {"base_title"}, text, else invalid_params. The execution may number
// the title of its session, and a candidate that a refused session.title receipt of a running execution of the session recorded; any other
// base is permission_denied. The answer is {"value": <the next free numbered title in the profile of the session>} as NextTitle gives it
// (nextTitle): a numbered base counts as its plain title, the plain title comes back when no session of the profile uses it or a numbered
// form of it, and otherwise the base with " #N", N one past the highest number in use. It writes nothing
func workerNextTitle(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"base_title"}); err != nil {
		return nil, err
	}
	base, ok := payload.Value("base_title").(string)
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "base_title", "the base title is not text")
	}
	var title sql.NullString
	var profile string
	if err := tx.QueryRowContext(ctx, `SELECT title, profile FROM sessions WHERE id = ?`, session).Scan(&title, &profile); err != nil {
		return nil, err
	}
	if !title.Valid || title.String != base {
		// Only a title the session has or a title attempt a receipt kept allows the numbering, so other receipts of the stream, such as
		// usage or activity, never take that permission away
		var attempted int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM worker_receipts r JOIN worker_executions w ON w.execution_id = r.execution_id
			WHERE w.session_id = ? AND w.status = ? AND json_valid(r.result_json) AND json_extract(r.result_json, '$.title_candidate') = ? LIMIT 1`,
			session, string(workers.StatusRunning), base).Scan(&attempted)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fault.Refuse(fault.ReasonPermissionDenied, "base_title", "the session neither has this title nor tried to take it")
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

// workerActivity is the operation session.activity: the payload is {"ts", "description", "provenance"}, the labels null or text and the
// stamp null or a number in epoch seconds that sessions.Trusted accepts, never a bool, else invalid_params. A null stamp takes the store
// clock. The body of Touch (touchActivity) stamps the session at that time with the description bounded and the provenance normalized, only
// when the stamp moves strictly forward. It answers {"value": null}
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
			return nil, fault.Refuse(fault.ReasonInvalidParams, "ts", "the activity time is not a number of seconds the store keeps")
		}
		when = at
	}
	if _, err := touchActivity(ctx, tx, session, when, textOr(description), textOr(provenance)); err != nil {
		return nil, err
	}
	return map[string]any{"value": nil}, nil
}

// workerActivityClear is the operation session.activity_clear: it takes an empty payload, and the body of ClearActivity (clearActivity)
// empties the description and sets the provenance to unknown, keeping the stamp. It answers {"value": null}
func workerActivityClear(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, nil); err != nil {
		return nil, err
	}
	if _, err := clearActivity(ctx, tx, session); err != nil {
		return nil, err
	}
	return map[string]any{"value": nil}, nil
}

// workerBillingRoute is the operation session.billing_route: the payload is {"provider", "base_url", "billing_mode"}, each null or text,
// else invalid_params. The route body (replaceBillingRoute) replaces the provider and base URL, null storing none, and the billing mode
// only when it is not null. The stored prompt stays. It answers {"value": null}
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

// workerAPIContent is the operation session.api_content: the payload is {"content", "api_content"}, the sent text being text, else
// invalid_params. The body setLatestSent stores it as the text sent to the model for the newest active user row of the session while that
// row's stored text is the content (contentOf). It answers {"value": <the rows changed, 0 or 1>}
func workerAPIContent(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"content", "api_content"}); err != nil {
		return nil, err
	}
	sent, ok := payload.Value("api_content").(string)
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "api_content", "the sent text is not text")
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

// workerMessageAPIContent is the operation session.message_api_content: the payload is {"row_id", "content", "api_content"}, the sent text
// being text and the row id a whole number above 0, else invalid_params. The body setSent stores the sent text on the active user row with
// that id in the session while its stored text is the content. It answers {"value": <the rows changed, 0 or 1>}
func workerMessageAPIContent(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"row_id", "content", "api_content"}); err != nil {
		return nil, err
	}
	sent, ok := payload.Value("api_content").(string)
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "api_content", "the sent text is not text")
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

// workerUserContent is the operation session.user_content: the payload is {"row_id", "content"}, and "display_metadata" beside them or
// not, with a row id that is a whole number above 0 and a content that is text or null, the text of a message, else invalid_params. The
// body rewriteUser rewrites the text of the active user row with that id in the session. With display metadata it also clears the text
// sent to the model and merges the metadata (displayPatch) into the stored one. It answers {"value": <the rows changed, 0 or 1>}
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
		return nil, fault.Refuse(fault.ReasonInvalidParams, "content", "the content of a message is its text")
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

// contentOf returns the stored text a message content as a payload sends it matches, in the encoding insert stores text: a text with every
// byte that is no UTF-8 replaced, and empty text for null. Any other value is no text a message holds, and false
func contentOf(value any) (string, bool) {
	switch content := value.(type) {
	case nil:
		return "", true
	case string:
		return strings.ToValidUTF8(content, "�"), true
	}
	return "", false
}

// rowID returns the message row id a payload sends: a whole number, never a bool or a float, above 0 when positive is set, else
// invalid_params
func rowID(value any, positive bool) (int64, error) {
	id, ok := value.(int64)
	if !ok || positive && id <= 0 {
		return 0, fault.Refuse(fault.ReasonInvalidParams, "row_id", "the row id is not a whole number of a stored row")
	}
	return id, nil
}

// setLatestSent stores sent as the text sent to the model for the newest active user row of the session, an empty sent text storing
// none, as insert stores it, in the caller's write, while that row's stored text is text, and returns how many rows it changed, 0 or 1.
// The store's own verb for the newest row and the receipt operation session.api_content share it
func setLatestSent(ctx context.Context, q querier, id, text, sent string) (int64, error) {
	result, err := q.ExecContext(ctx, `UPDATE messages SET api_content = NULLIF(?, '') WHERE id = (SELECT id FROM messages WHERE session_id = ?
		AND role = 'user' AND active = 1 ORDER BY id DESC LIMIT 1) AND content IS ?`, authority.StoredText(sent), id, strings.ToValidUTF8(text, "�"))
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// setSent stores sent as the text sent to the model for the active user row with id message in the session, an empty sent text storing
// none, as insert stores it, in the caller's write, while its stored text is text, and returns how many rows it changed, 0 or 1. A row of
// another session, of another role or rewound is left as it is. The store's own verb for one row and the receipt operation
// session.message_api_content share it
func setSent(ctx context.Context, q querier, id string, message int64, text, sent string) (int64, error) {
	result, err := q.ExecContext(ctx, `UPDATE messages SET api_content = NULLIF(?, '') WHERE id = ? AND session_id = ? AND role = 'user'
		AND active = 1 AND content IS ?`, authority.StoredText(sent), message, id, strings.ToValidUTF8(text, "�"))
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// rewriteUser rewrites the text of the active user row with id message in the session, in the caller's write, and returns how many rows it
// changed, 0 or 1. A nil metadata leaves the display metadata and the text sent to the model as they are. A metadata that is not nil
// clears the text sent to the model, so the next replay sends the new text, and merges the JSON object it holds into the row's display
// metadata: a key of the object wins, a null value removes its key, and keys another writer added, such as reactions, stay. Empty
// metadata merges nothing, and metadata the merge leaves empty is stored as none. The store's own row rewrite (SetUserText) and the receipt
// operation session.user_content share it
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

// displayPatch returns the display metadata a rewrite merges, as JSON object text: an object that is not empty as it is, text that holds
// such an object as that object, and empty text for anything else, which merges nothing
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

// createFacts pairs each identity key of session.create with the column of the session row that holds the fact. The owner reserves these
// facts: a create may repeat one but never set or change it
var createFacts = []struct{ key, column string }{
	{"user_id", "user_id"}, {"session_key", "session_key"}, {"chat_id", "chat_id"}, {"chat_type", "chat_type"}, {"thread_id", "thread_id"},
	{"parent_session_id", "parent_session_id"}, {"cwd", "cwd"}, {"profile_name", "profile"}, {"git_repo_root", "git_repo_root"},
	{"origin_json", "origin_json"}, {"display_name", "display_name"},
}

// workerCreate is the operation session.create, the constructor upsert on the session row the owner made: the payload is {"source"} and any
// of model, model_config, system_prompt and the keys of createFacts, else invalid_params. The source is the surface the session runs on,
// and the operation refuses with permission_denied a session row that does not exist, a source other than the session's surface and an
// identity fact that differs from the stored text, an unset fact reading as empty text. Then a model or prompt that is neither null nor text
// is invalid_params, and so are settings that are not an object of workers.Constructor keys. The constructor body (fillSession) fills the
// model, the prompt and the source the row lacks, and lands the settings. It answers {"value": <the session id>}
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
		return nil, fault.Refuse(fault.ReasonPermissionDenied, "session_id", "a worker never makes a session row")
	}
	if err != nil {
		return nil, err
	}
	source, ok := payload.Value("source").(string)
	if !ok || source != stored[0] {
		return nil, fault.Refuse(fault.ReasonPermissionDenied, "source", "the source is not the surface the session runs on")
	}
	for i, fact := range createFacts {
		value := payload.Value(fact.key)
		if value == nil {
			continue
		}
		if text, ok := value.(string); !ok || text != stored[i+1] {
			return nil, fault.Refuse(fault.ReasonPermissionDenied, fact.key, "the owner keeps this fact of the session, and a create only repeats it")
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
			return nil, fault.Refuse(fault.ReasonInvalidParams, "model_config", "the settings are not a JSON object")
		}
		config = make(map[string]any, object.Len())
		for _, key := range object.Keys() {
			if !slices.Contains(workers.Constructor, key) {
				return nil, fault.Refuse(fault.ReasonInvalidParams, "model_config", "the settings name a key a create does not take")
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

// workerEnd is the operation session.end: the payload is {"end_reason"}, text that is not empty, else invalid_params. The end body
// (endSession) ends the session unless it ended already, so the first reason stays. It answers {"value": null}
func workerEnd(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"end_reason"}); err != nil {
		return nil, err
	}
	reason, ok := payload.Value("end_reason").(string)
	if !ok || reason == "" {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "end_reason", "the end reason is not text")
	}
	if _, err := endSession(ctx, tx, session, authority.StoredText(reason)); err != nil {
		return nil, err
	}
	return map[string]any{"value": nil}, nil
}

// endSession ends the session with reason in the caller's write unless it ended already, so the first reason stays, and reports whether
// it ended the session. An end it writes for a reason that starts the chat over moves the conversation generation of the chat
// (endAndBump). The store's own End and the receipt operation session.end share it
func endSession(ctx context.Context, tx *sql.Tx, id, reason string) (bool, error) {
	return endAndBump(ctx, tx, endSQL, []any{now(), reason, id}, id, reason)
}

// workerLifecycle is the operation session.lifecycle: it takes an empty payload and answers {"value": <the workers.Lifecycle that the
// newest message of the session says, lifecycleOf>}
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

// lifecycleOf returns what the newest message of the session, of any visibility, says about its last turn, by the rule of
// sessions.TurnStatus over its role, its tool calls and its finish reason, and workers.LifecycleEmpty for a session with no message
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

// workerPrompt is the operation session.prompt: the payload is {"system_prompt"}, null or text, else invalid_params. The prompt body of
// SetSystemPrompt (storePrompt) stores it once by its hash, null or empty text clearing it, and keeps the stored tool names. It answers
// {"value": null}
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

// workerSidecars is the operation session.sidecars: the payload is {"patch"}, an object whose keys are all in workers.Sidecars, else
// invalid_params. The settings body of Update (mergeConfig) merges it into the model settings, a null value removing its key. It answers
// {"value": null}
func workerSidecars(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"patch"}); err != nil {
		return nil, err
	}
	object, ok := payload.Value("patch").(*jsonx.Object)
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "patch", "the patch is not a JSON object")
	}
	patch := make(map[string]any, object.Len())
	for _, key := range object.Keys() {
		if !slices.Contains(workers.Sidecars, key) {
			return nil, fault.Refuse(fault.ReasonInvalidParams, "patch", "the patch names a setting a worker does not keep")
		}
		patch[key] = object.Value(key)
	}
	if err := mergeConfig(ctx, tx, session, patch); err != nil {
		return nil, err
	}
	return map[string]any{"value": nil}, nil
}

// workerTools is the operation session.tools: the payload is {"tool_names"}, a tool pin (toolPin) or null, else invalid_params. The pin
// body (storeToolPin) keeps it once by its hash and names it in the session's tools_hash, null clearing it. It answers {"value": null}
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

// toolPin returns the JSON text of a tool pin as a worker sent it, nil for a null pin. A pin is a list of tool names, each text of 1 to
// 256 characters, or an object with version text and a tools list, and beside them delegation_backend text of at most 64 characters or
// nothing. The text is the pin as Python's json.dumps writes it with no arguments, at most workers.MaxPayload bytes. Anything else is
// invalid_params
func toolPin(value any) ([]byte, error) {
	refuse := func(detail string) error { return fault.Refuse(fault.ReasonInvalidParams, "tool_names", detail) }
	switch pin := value.(type) {
	case nil:
		return nil, nil
	case []any:
		for _, name := range pin {
			if text, ok := name.(string); !ok || text == "" || characters(text) > 256 {
				return nil, refuse("a pinned tool name is not text of 1 to 256 characters")
			}
		}
	case *jsonx.Object:
		version, versioned := pin.Get("version")
		tools, listed := pin.Get("tools")
		if !versioned || !listed {
			return nil, refuse("a versioned pin holds a version and its tools")
		}
		for _, key := range pin.Keys() {
			if key != "version" && key != "tools" && key != "delegation_backend" {
				return nil, refuse("a versioned pin holds only a version, its tools and its delegation backend")
			}
		}
		if _, ok := version.(string); !ok {
			return nil, refuse("the version of the pin is not text")
		}
		if _, ok := tools.([]any); !ok {
			return nil, refuse("the tools of the pin are not a list")
		}
		if backend, sent := pin.Get("delegation_backend"); sent {
			if text, ok := backend.(string); !ok || characters(text) > 64 {
				return nil, refuse("the delegation backend of the pin is not text of at most 64 characters")
			}
		}
	default:
		return nil, refuse("the pin is neither null, a list of tool names nor a versioned pin")
	}
	data, err := jsonx.Dumps(value, jsonx.Style{})
	if err != nil {
		return nil, refuse("the pin has no JSON form")
	}
	if len(data) > workers.MaxPayload {
		return nil, refuse("the pin is larger than 4 MiB")
	}
	return data, nil
}

// workerTailRole is the operation session.tail_role: it takes an empty payload and answers {"value": <the role of the newest active
// message of the session that is not a system message, tailRole, null for none>}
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

// workerRowRole is the operation session.row_role: the payload is {"row_id"}, a whole number, else invalid_params, and it answers
// {"value": <the role of the active row with that id in the session, rowRole, null for none>}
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

// tailRole returns the stored role of the newest active row of the session that is not a system row, an empty string when it has none.
// The store's own read of the last role and the receipt operation session.tail_role share it
func tailRole(ctx context.Context, q querier, id string) (string, error) {
	var found string
	err := q.QueryRowContext(ctx, `SELECT role FROM messages WHERE session_id = ? AND active = 1 AND role <> 'system' ORDER BY id DESC LIMIT 1`,
		id).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return found, err
}

// rowRole returns the stored role of the row with id message while it is active and in the session, an empty string otherwise. The store's
// own read of a row's role and the receipt operation session.row_role share it
func rowRole(ctx context.Context, q querier, id string, message int64) (string, error) {
	var found string
	err := q.QueryRowContext(ctx, `SELECT role FROM messages WHERE id = ? AND session_id = ? AND active = 1`, message, id).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return found, err
}

// nullText returns the text for an answer, and nil, which the answer holds as null, for empty text
func nullText(text string) any {
	if text == "" {
		return nil
	}
	return text
}

// workerAppend is the operation transcript.append: the payload is {"messages"}, and "turn_lease_holder" beside it or not, with rows of
// the session as compressionRows reads them (at most workers.MaxBatch, each the protojson object of a message of the user, assistant,
// system or tool role, and a row id only of a row of the session, else permission_denied) and a holder that is null or identity text, else
// invalid_params. The append body of Append (appendTx) then stores the rows under the transcript write guards: a lost turn lease refuses
// with fault.TurnLeaseLost, and a session a summary ended with a *fault.CompressionClosed, also for an empty list. A row that names a
// stored row, by its id, by its uid with its version or as a restored copy of it, is not stored again: it repairs or adopts that row
// (mendRow), and its annotation carries the part of the row the append lent (lendRows). The append writes no activity, which the execution
// stamps through session.activity. It answers workers.AppendResult: the rows stored, and the row state of each row sent
// (workers.Annotations), in order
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

// workerUsage is the operation usage.main: the surface label under source is set aside first, text kept and any other value dropped, and
// the rest is a usage report of workers.UsageKeys (usageDelta). A prompt cache clock the report carries gets the context generation of the
// session (stampClock), while the receipt digest covers it as sent. The accounting body (applyUsage) then writes the report, absolute or
// not, and a clock of empty text, which applyUsage takes for no clock, replaces the stored clock as any clock text does, so the session
// has no clock to read after it. The label fills the source of the session and of its compression ancestors while unset (stampSource). It
// answers {"value": null}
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

// workerAuxUsage is the operation usage.auxiliary: a usage report of workers.AuxUsageKeys (usageDelta), which refuses a source among
// them, with a task that is not empty, else invalid_params. The helper usage body (attributeAuxiliary) records it on the attribution row of
// its task alone, counting one call when the report names no call count. It answers {"value": null}
func workerAuxUsage(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	delta, _, err := usageDelta(payload, workers.AuxUsageKeys)
	if err != nil {
		return nil, err
	}
	if delta.Task == "" {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "task", "a helper usage names its task")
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

// usageCounters maps each counter key of a usage report to the field of a delta that keeps it
func usageCounters(delta *sessions.UsageDelta) map[string]*int64 {
	t := &delta.Tokens
	return map[string]*int64{"input_tokens": &t.Input, "output_tokens": &t.Output, "cache_read_tokens": &t.CacheRead,
		"cache_write_tokens": &t.CacheWrite, "reasoning_tokens": &t.Reasoning, "api_call_count": &delta.Calls}
}

// usageDelta reads a usage report whose keys are all in allowed, else invalid_params, and returns it as a delta and whether it is
// absolute. Each token count and the call count is a whole number from 0 to workers.UsageCountMax, never a bool or a float; each cost is
// null or a number from 0 to workers.UsageCostMax; absolute is a bool; and every other value is null or text of at most
// workers.UsageTextMax characters. A value outside its bound is invalid_params, named by its key. The model, provider, base URL and
// billing mode form the route of the delta, which names a model when the model is text. A prompt cache clock is checked here and stamped by
// the caller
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
				return delta, false, fault.Refuse(fault.ReasonInvalidParams, key, "a count is a whole number from 0 to 2^53")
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
				return delta, false, fault.Refuse(fault.ReasonInvalidParams, key, "a cost is null or a number from 0 to 1e12")
			}
			if key == "estimated_cost_usd" {
				delta.Estimated = cost
			} else {
				delta.Actual = &cost
			}
		case "absolute":
			flag, ok := value.(bool)
			if !ok {
				return delta, false, fault.Refuse(fault.ReasonInvalidParams, key, "absolute is true or false")
			}
			absolute = flag
		default:
			if value == nil {
				continue
			}
			text, ok := value.(string)
			if !ok || characters(text) > workers.UsageTextMax {
				return delta, false, fault.Refuse(fault.ReasonInvalidParams, key, "the value is null or text of at most 4096 characters")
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

// characters counts the characters of text as the payload holds it, as Python counts them: a lone surrogate, which the payload keeps as the
// three bytes UTF-8 would give its code point, is one character, and so is each other byte that is no UTF-8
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

// workerTurn returns the operation turn.acquire, or turn.renew with renew: the payload is exactly {"holder", "ttl_seconds"}, a holder of
// identity text and a lease time from 0.1 to 3600 seconds, never a bool, else invalid_params. The lease is the one of the conversation of
// the session (leaseKey), which the coordination facet serves to the owner's own turns. An acquire is its claim (claimLease) inside the
// receipt: a lease that expired at or before now, or whose holder names a process that ended, is taken over, a live lease of the same
// holder answers true and keeps its expiry, and a live lease of another holder answers false. A renew moves the expiry of the lease the
// holder has to now plus the lease time, expired or not, and answers whether it had one. Both answer {"value": <bool>}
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

// textOr returns the text p points at, and an empty string for a nil p
func textOr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
