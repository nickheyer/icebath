package api

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsserver "github.com/lotekrelay/icebath/v2/internal/sessions/server"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	toolsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// sessionRoutes returns session CRUD, transcript, chat, model-lock, and analytics routes.
func (a *API) sessionRoutes() []Route {
	return []Route{
		{Name: "sessions", Method: http.MethodGet, Path: "/api/sessions", Handle: a.listSessions},
		{Name: "session_create", Method: http.MethodPost, Path: "/api/sessions", Handle: a.createSession},
		{Name: "session", Method: http.MethodGet, Path: "/api/sessions/{session_id}", Handle: a.getSession},
		{Name: "session_update", Method: http.MethodPatch, Path: "/api/sessions/{session_id}", Handle: a.patchSession},
		{Name: "session_delete", Method: http.MethodDelete, Path: "/api/sessions/{session_id}", Handle: a.deleteSession},
		{Name: "session_messages", Method: http.MethodGet, Path: "/api/sessions/{session_id}/messages", Handle: a.sessionMessages},
		{Name: "session_message", Method: http.MethodGet, Path: "/api/sessions/{session_id}/messages/{message}", Handle: a.sessionMessage},
		{Name: "session_timeline", Method: http.MethodGet, Path: "/api/sessions/{session_id}/timeline", Handle: a.sessionTimeline},
		{Name: "session_prompt_page", Method: http.MethodGet, Path: "/api/sessions/{session_id}/prompts/{message}/page", Handle: a.sessionPromptPage},
		{Name: "session_transcript", Method: http.MethodGet, Path: "/api/sessions/{session_id}/transcript", Handle: a.sessionTranscript},
		{Name: "session_fork", Method: http.MethodPost, Path: "/api/sessions/{session_id}/fork", Handle: a.forkSession},
		{Name: "session_chat", Method: http.MethodPost, Path: "/api/sessions/{session_id}/chat", Handle: a.sessionChat},
		{Name: "session_chat_stream", Method: http.MethodPost, Path: "/api/sessions/{session_id}/chat/stream", Handle: a.sessionChatStream},
		{Name: "session_model_lock", Method: http.MethodPost, Path: "/api/sessions/{session_id}/model", Handle: a.sessionModel},
		{Name: "usage_analytics", Method: http.MethodGet, Path: "/api/analytics/usage", Handle: a.usageAnalytics},
	}
}

// stamp converts a protobuf timestamp to fractional Unix seconds, or nil if unset.
func stamp(at *timestamppb.Timestamp) any {
	if at == nil || at.AsTime().IsZero() || at.AsTime().Unix() <= 0 {
		return nil
	}
	return float64(at.AsTime().UnixMilli()) / 1000
}

// usageFields formats a usage analytics row into the response field map.
func usageFields(row sessions.UsageRow) map[string]any {
	sum := func(n *int64) any {
		if n == nil {
			return nil
		}
		return *n
	}
	var last, mean any
	if !row.LastUsed.IsZero() && row.LastUsed.Unix() > 0 {
		last = float64(row.LastUsed.UnixMilli()) / 1000
	}
	if row.AverageTokens != nil {
		mean = *row.AverageTokens
	}
	return map[string]any{"day": row.Day, "model": row.Model, "billing_provider": row.Provider, "task": row.Task, "input_tokens": sum(row.Input),
		"output_tokens": sum(row.Output), "cache_read_tokens": sum(row.CacheRead), "cache_write_tokens": sum(row.CacheWrite),
		"reasoning_tokens": sum(row.Reasoning), "estimated_cost": row.Estimated, "actual_cost": row.Actual, "sessions": row.Sessions,
		"api_calls": sum(row.Calls), "tool_calls": sum(row.ToolCalls), "last_used_at": last, "avg_tokens_per_session": mean}
}

// usageAnalytics returns profile usage breakdowns over the requested day window (default 30, max 365).
func (a *API) usageAnalytics(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	store, err := a.runner.Store(cfg)
	if err != nil {
		return err
	}
	days := max(counted(r, "days", 30, 365), 1)
	ctx, profile, after := r.Context(), cfg.Profile(), time.Now().Add(-time.Duration(days)*24*time.Hour)
	totals, err := store.UsageSummary(ctx, profile, after, Flag(r.URL.Query().Get("model_rows_only"), false))
	if err != nil {
		return err
	}
	summed := usageFields(totals)
	out := map[string]any{"object": "icebath.analytics.usage", "profile": profile, "period_days": days, "totals": map[string]any{
		"total_input": summed["input_tokens"], "total_output": summed["output_tokens"], "total_cache_read": summed["cache_read_tokens"],
		"total_reasoning": summed["reasoning_tokens"], "total_estimated_cost": summed["estimated_cost"],
		"total_actual_cost": summed["actual_cost"], "total_sessions": summed["sessions"], "total_api_calls": summed["api_calls"]}}
	// Populate each breakdown slice with its projected fields.
	for _, read := range []struct {
		name   string
		rows   func(sessions.Store, context.Context, string, time.Time) ([]sessions.UsageRow, error)
		fields []string
	}{
		{"daily", sessions.Store.DailyUsage, []string{"day", "input_tokens", "output_tokens", "cache_read_tokens", "reasoning_tokens",
			"estimated_cost", "actual_cost", "sessions", "api_calls"}},
		{"by_model", sessions.Store.ModelUsage, []string{"model", "input_tokens", "output_tokens", "estimated_cost", "sessions", "api_calls"}},
		{"routes", sessions.Store.SessionRoutes, []string{"model", "billing_provider", "input_tokens", "output_tokens", "cache_read_tokens",
			"reasoning_tokens", "estimated_cost", "actual_cost", "sessions", "api_calls", "tool_calls", "last_used_at", "avg_tokens_per_session"}},
		{"route_tool_calls", sessions.Store.RouteToolCalls, []string{"model", "billing_provider", "tool_calls"}},
		{"call_routes", sessions.Store.CallRoutes, []string{"model", "billing_provider", "input_tokens", "output_tokens", "cache_read_tokens",
			"reasoning_tokens", "estimated_cost", "actual_cost", "sessions", "api_calls", "last_used_at", "avg_tokens_per_session"}},
		{"by_task", sessions.Store.TaskRoutes, []string{"model", "task", "billing_provider", "input_tokens", "output_tokens", "cache_read_tokens",
			"reasoning_tokens", "estimated_cost", "sessions", "api_calls", "last_used_at"}},
	} {
		rows, err := read.rows(store, ctx, profile, after)
		if err != nil {
			return err
		}
		told := make([]any, 0, len(rows))
		for _, row := range rows {
			all, kept := usageFields(row), map[string]any{}
			for _, name := range read.fields {
				kept[name] = all[name]
			}
			told = append(told, kept)
		}
		out[read.name] = told
	}
	Write(w, http.StatusOK, out)
	return nil
}

// sessionTold formats a session record for API responses, including effective model lock and concurrency fences.
func (a *API) sessionTold(session *sessionsv1.Session) map[string]any {
	used := session.GetUsage()
	provider, model, held := session.GetProvider(), session.GetModel(), Hold{}
	if agent, ok := capability[Agent](&a.Registry); ok {
		held = agent.Held(session)
		provider, model = strs.Filled(held.Provider, provider), strs.Filled(held.Model, model)
	}
	var parent any
	if from := session.GetParentId(); from != "" {
		parent = from
	}
	var title any
	if session.GetTitle() != "" {
		title = session.GetTitle()
	}
	return map[string]any{"id": session.GetId(), "source": session.GetSource(), "surface": sessions.Surface(session),
		"user_id": session.GetPeer().GetUserId(), "model": model, "provider": provider, "title": title, "profile": session.GetProfile(),
		"directory": session.GetDirectory(), "started_at": stamp(session.GetCreated()), "ended_at": stamp(session.GetEnded()),
		"end_reason": session.GetEndReason(), "message_count": session.GetMessages(), "tool_call_count": session.GetToolCalls(),
		"input_tokens": used.GetInput(), "output_tokens": used.GetOutput(), "cache_read_tokens": used.GetCacheRead(),
		"cache_write_tokens": used.GetCacheWrite(), "reasoning_tokens": used.GetReasoning(), "estimated_cost_usd": used.GetEstimatedCost(),
		"actual_cost_usd": used.GetActualCost(), "api_call_count": used.GetApiCalls(), "parent_session_id": parent,
		"last_active": stamp(session.GetUpdated()), "preview": session.GetPreview(), "pinned": session.GetPinned(),
		"archived": session.GetArchived(), "hidden": session.GetHidden(), "unread": session.GetUnread(), "turn_running": session.GetTurnRunning(), "has_system_prompt": sessionPrompt(session) != "",
		"has_model_config": held != (Hold{}), "reasoning_effort": held.Effort, "service_tier": held.Speed,
		"is_internal_child": session.GetSource() == sessions.SourceSubagent, "relation": session.GetRelation(), "status": session.GetStatus(),
		"runtime_revision": session.GetRuntimeRevision(), "runtime_generation": session.GetRuntimeGeneration()}
}

// sessionAnswer writes a single session JSON response.
func (a *API) sessionAnswer(w http.ResponseWriter, status int, session *sessionsv1.Session) {
	Write(w, status, map[string]any{"object": "icebath.session", "session": a.sessionTold(session)})
}

// counted parses a non-negative integer query parameter, falling back to otherwise and clamping to most.
func counted(r *http.Request, name string, otherwise, most int) int {
	n, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get(name)))
	if err != nil || n < 0 {
		return otherwise
	}
	return min(n, most)
}

// typedResult is a typed tool result in its protobuf JSON form, with the field names of icebath.tools.v1.ToolResult, or nil when
// there is none.
func typedResult(result *toolsv1.ToolResult) json.RawMessage {
	if result == nil {
		return nil
	}
	encoded, err := (protojson.MarshalOptions{UseProtoNames: true}).Marshal(result)
	if err != nil {
		return nil
	}
	return encoded
}

// registry returns the tool registry, or nil when tools are unconfigured.
func (a *API) registry() *tools.Registry {
	if a.tools == nil {
		return nil
	}
	return &a.tools.Registry
}

// show returns message with hidden tool call arguments redacted and each tool call labelled when a tool registry is attached.
func (a *API) show(ctx context.Context, cfg *config.Config, message *sessionsv1.Message) *sessionsv1.Message {
	if registry := a.registry(); registry != nil && message != nil {
		return sessionsserver.Labelled(lang.Of(ctx), registry, registry.Show(cfg, message))
	}
	return message
}

// seen projects a stored message with intermediate commentary, redacted hidden tool arguments, and localized tool labels.
func (a *API) seen(ctx context.Context, cfg *config.Config) func(*sessionsv1.Message) *sessionsv1.Message {
	project := sessionsserver.Projection(cfg, a.sessions)
	return func(message *sessionsv1.Message) *sessionsv1.Message {
		return a.show(ctx, cfg, project(message))
	}
}

// enumName strips prefix from a protobuf enum string and lowercases it, returning empty for unspecified values.
func enumName(name, prefix string) string {
	trimmed := strings.ToLower(strings.TrimPrefix(name, prefix))
	if trimmed == "unspecified" {
		return ""
	}
	return trimmed
}

// previewed parses tool_preview_chars and returns a tool preview configuration, or nil if unset.
func previewed(r *http.Request, registry *tools.Registry, profile string) (*sessions.Previews, error) {
	text := strings.TrimSpace(r.URL.Query().Get("tool_preview_chars"))
	if text == "" {
		return nil, nil
	}
	chars, err := strconv.Atoi(text)
	if err != nil {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "tool_preview_chars", "The tool preview length must be a whole number.")
	}
	return sessionsserver.Previews(registry, profile, chars), nil
}

// wholeNumber parses an optional 64-bit integer parameter, returning an invalid_params refusal on parse failure.
func wholeNumber(text, name string) (int64, bool, error) {
	if text = strings.TrimSpace(text); text == "" {
		return 0, false, nil
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0, false, fault.Refuse(fault.ReasonInvalidParams, name, "The "+strings.ReplaceAll(name, "_", " ")+" must be a whole number.")
	}
	return n, true, nil
}

// notThere translates sessions.ErrNotFound into a 404 session_not_found failure.
func notThere(err error, ref string) error {
	if errors.Is(err, sessions.ErrNotFound) {
		return missing("session_not_found", "Session %s was not found.", ref)
	}
	return err
}

// readTarget resolves the session ID from which transcript reads should pull messages.
func readTarget(r *http.Request, store sessions.Store, cfg *config.Config, session *sessionsv1.Session) (string, error) {
	target, err := sessionsserver.ReadTarget(r.Context(), store, cfg.Profile(), session.GetId())
	return target, notThere(err, session.GetId())
}

// writer returns a receipted session writer scoped to the authenticated API client.
func (a *API) writer(ctx context.Context) sessionsserver.Writer {
	return sessionsserver.Writer{Principal: authority.PrincipalAPI.With(server.KeyID(ctx)), Sessions: a.sessions}
}

// fences holds optional idempotency and optimistic concurrency fields for session mutations.
type fences struct {
	request              string
	revision, generation *int64
}

// check refuses a revision or a generation below 0
func (f fences) check() error {
	for _, counter := range []struct {
		name  string
		value *int64
	}{{"expected_revision", f.revision}, {"expected_generation", f.generation}} {
		if counter.value != nil && *counter.value < 0 {
			return fault.Refuse(fault.ReasonInvalidParams, counter.name, "The "+strings.ReplaceAll(counter.name, "_", " ")+" must be 0 or more.")
		}
	}
	return nil
}

// queryFences parses request_id, expected_revision, and expected_generation from URL query parameters.
func queryFences(r *http.Request) (fences, error) {
	query := r.URL.Query()
	out := fences{request: strings.TrimSpace(query.Get("request_id"))}
	for _, counter := range []struct {
		name string
		into **int64
	}{{"expected_revision", &out.revision}, {"expected_generation", &out.generation}} {
		n, named, err := wholeNumber(query.Get(counter.name), counter.name)
		if err != nil {
			return fences{}, err
		}
		if named {
			*counter.into = &n
		}
	}
	return out, out.check()
}

// bodyFences parses request_id, expected_revision, and expected_generation from a JSON request body.
func bodyFences(body map[string]json.RawMessage) (fences, error) {
	var out fences
	if raw, ok := body["request_id"]; ok && string(raw) != "null" {
		if json.Unmarshal(raw, &out.request) != nil {
			return fences{}, fault.Refuse(fault.ReasonInvalidParams, "request_id", "The request id must be text.")
		}
		out.request = strings.TrimSpace(out.request)
	}
	for _, counter := range []struct {
		name string
		into **int64
	}{{"expected_revision", &out.revision}, {"expected_generation", &out.generation}} {
		raw, ok := body[counter.name]
		if !ok || string(raw) == "null" {
			continue
		}
		var n int64
		if json.Unmarshal(raw, &n) != nil {
			return fences{}, fault.Refuse(fault.ReasonInvalidParams, counter.name,
				"The "+strings.ReplaceAll(counter.name, "_", " ")+" must be a whole number.")
		}
		*counter.into = &n
	}
	return out, out.check()
}

// pathSession resolves the session store and target session from the session_id path parameter.
func (a *API) pathSession(r *http.Request, cfg *config.Config) (sessions.Store, *sessionsv1.Session, error) {
	store, err := a.runner.Store(cfg)
	if err != nil {
		return nil, nil, err
	}
	session, err := a.resolve(r.Context(), cfg, store, r.PathValue("session_id"))
	return store, session, err
}

// listSessions returns paginated sessions for the profile ordered by recent activity.
func (a *API) listSessions(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	store, err := a.runner.Store(cfg)
	if err != nil {
		return err
	}
	query := r.URL.Query()
	// The store reads a limit of 0 as no limit at all, so a page holds at least one session.
	limit, offset := max(counted(r, "limit", 50, 200), 1), counted(r, "offset", 0, 1_000_000)
	title := strings.TrimSpace(query.Get("title"))
	filter := &sessionsv1.Filter{Limit: int32(limit), Offset: int32(offset), Source: strings.TrimSpace(query.Get("source")),
		UserId:  strings.TrimSpace(query.Get("user_id")),
		Profile: cfg.Profile(), IncludeChildren: Flag(query.Get("include_children"), false), Title: title, IncludePinned: true,
		IncludeHidden: Flag(query.Get("include_hidden"), false), IncludeArchived: Flag(query.Get("include_archived"), false),
		Search: strings.TrimSpace(query.Get("search")), IncludeEmpty: true, IncludeOwned: true}
	listed, more, err := store.List(r.Context(), filter)
	if err != nil {
		return err
	}
	// Annotate sessions that currently have an active turn running in a live process.
	sessionsserver.MarkRunning(r.Context(), store, cfg.Profile(), listed...)
	data := make([]any, 0, len(listed))
	for _, session := range listed {
		data = append(data, a.sessionTold(session))
	}
	Write(w, http.StatusOK, map[string]any{"object": "list", "data": data, "limit": limit, "offset": offset, "has_more": more})
	return nil
}

// ModelConfig key storing a per-session custom system prompt.
const promptKey = authority.APISystemPrompt

// sessionPrompt extracts the custom system prompt from a session's ModelConfig, or empty if unset.
func sessionPrompt(session *sessionsv1.Session) string {
	var held map[string]any
	if json.Unmarshal([]byte(session.GetModelConfig()), &held) != nil {
		return ""
	}
	prompt, _ := held[promptKey].(string)
	return prompt
}

// Allowed pattern for client-supplied session IDs (safe for filenames and HTTP headers).
var sessionID = lazyRegexp(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,255}$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// createSession creates a session in the profile using optional id, title, directory, model, and system prompt fields.
func (a *API) createSession(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	var body map[string]json.RawMessage
	if err := Optional(w, r, &body); err != nil {
		return err
	}
	// Parse optional string fields strictly as JSON strings.
	text := func(name, code string) (string, error) {
		raw, ok := body[name]
		if !ok || string(raw) == "null" {
			return "", nil
		}
		var value string
		if json.Unmarshal(raw, &value) != nil {
			return "", &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: code, Param: name,
				Message: name + " must be a string."}
		}
		return value, nil
	}
	// The fields are read in a fixed order, so a request with two malformed fields always hears about the same one.
	fields := map[string]string{}
	for _, field := range []struct{ name, code string }{{"id", "invalid_session_id"}, {"session_id", "invalid_session_id"},
		{"title", "invalid_title"}, {"system_prompt", "invalid_system_prompt"}, {"directory", "invalid_directory"}, {"model", "invalid_model"},
		{"provider", "invalid_provider"}, {"user_id", "invalid_user_id"}} {
		value, err := text(field.name, field.code)
		if err != nil {
			return err
		}
		fields[field.name] = strings.TrimSpace(value)
	}
	store, err := a.runner.Store(cfg)
	if err != nil {
		return err
	}
	ctx := r.Context()
	id := strs.Filled(fields["id"], fields["session_id"])
	if id != "" {
		if !sessionID().MatchString(id) {
			return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_session_id",
				Message: "Invalid session id. Use 1 to 256 letters, digits, dots, colons, hyphens, or underscores, starting " +
					"with a letter or digit."}
		}
		if _, err := store.Get(ctx, id); err == nil {
			return claimed(id)
		}
	}
	title, err := sessions.SanitizeTitle(fields["title"])
	if err != nil {
		return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_title", Param: "title", Message: err.Error()}
	}
	// A create titled as the Bot Session without an id is a peer's create-if-missing: the bots plugin answers it with the Bot Session.
	if id == "" {
		if answered, err := a.botCreate(w, r, cfg, title, slices.Sorted(maps.Keys(body))); answered || err != nil {
			return err
		}
	}
	// The folder is checked before anything is made, with the rules SessionService.Create and /v1/runs apply to a new folder (API.folder).
	dir, err := a.folder(cfg, fields["directory"])
	if err != nil {
		return err
	}
	if title != "" {
		if title, err = store.NextTitle(ctx, cfg.Profile(), title); err != nil {
			return err
		}
	}
	made := &sessionsv1.Session{Id: id, Profile: cfg.Profile(), Source: Source, Directory: dir, Title: title, TitleSource: sessions.TitleUser}
	who, err := named(r, keyHeader)
	if err != nil {
		return err
	}
	if who = strs.Filled(who, fields["user_id"]); who != "" {
		made.Peer = &sessionsv1.Peer{UserId: who, SessionKey: who}
	}
	held, _, err := a.hold(cfg, fields["model"], fields["provider"])
	if err != nil {
		return err
	}
	if options, ok := body["model_options"]; ok {
		wrapped, _ := json.Marshal(map[string]json.RawMessage{"model_options": options})
		tuning, err := tuned(wrapped)
		if err != nil {
			return err
		}
		held.Effort, held.Speed = strs.Filled(tuning.effort, held.Effort), strs.Filled(tuning.speed, held.Speed)
	}
	if fields["system_prompt"] != "" {
		held, _ := json.Marshal(map[string]any{promptKey: fields["system_prompt"]})
		made.ModelConfig = string(held)
	}
	session, err := store.Create(ctx, made)
	if err != nil {
		// Detect concurrent creation with the same custom ID.
		if _, there := store.Get(ctx, id); id != "" && there == nil {
			return claimed(id)
		}
		return err
	}
	// Apply the requested model lock immediately and roll back session creation if locking fails.
	if held != (modelRoute{}) {
		if err := a.holding(ctx, session.GetId(), held); err != nil {
			return errors.Join(err, a.drop(ctx, store, session.GetId()))
		}
		if session, err = store.Get(ctx, session.GetId()); err != nil {
			return err
		}
	}
	a.sessionAnswer(w, http.StatusCreated, session)
	return nil
}

// claimed returns a 409 Conflict failure when a session ID already exists.
func claimed(id string) *failure {
	return &failure{Status: http.StatusConflict, Kind: invalidRequest, Code: "session_exists",
		Message: "Session " + id + " already exists. Choose a different id or omit it."}
}

// holding locks a session to a model route or clears the lock when held is zero.
func (a *API) holding(ctx context.Context, session string, held modelRoute) error {
	agent, err := a.agent()
	if err != nil {
		return err
	}
	if err := agent.Hold(ctx, session, Hold{Provider: held.Provider, Model: held.Model, Effort: held.Effort, Speed: held.Speed}); err != nil {
		return &failure{Status: http.StatusConflict, Kind: invalidRequest, Code: "model_lock_unavailable",
			Message: "Failed to lock session model. " + strs.Full(err.Error())}
	}
	return nil
}

// getSession returns metadata for a single session.
func (a *API) getSession(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	store, session, err := a.pathSession(r, cfg)
	if err != nil {
		return err
	}
	sessionsserver.MarkRunning(r.Context(), store, cfg.Profile(), session)
	a.sessionAnswer(w, http.StatusOK, session)
	return nil
}

// patchSession updates session title, flags, system prompt, or end reason with optional receipted fences.
func (a *API) patchSession(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	store, session, err := a.pathSession(r, cfg)
	if err != nil {
		return err
	}
	var body map[string]json.RawMessage
	if err := Decode(w, r, &body); err != nil {
		return err
	}
	allowed := []string{"title", "pinned", "archived", "hidden", "unread", "end_reason", "system_prompt", "request_id", "expected_revision",
		"expected_generation"}
	var unknown []string
	for name := range body {
		if !slices.Contains(allowed, name) {
			unknown = append(unknown, name)
		}
	}
	if slices.Sort(unknown); len(unknown) > 0 {
		return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "unsupported_session_fields",
			Message: "Unsupported session fields: " + strs.And(unknown) + ". Supported fields: " + strs.And(allowed) + "."}
	}
	fenced, err := bodyFences(body)
	if err != nil {
		return err
	}
	ctx := r.Context()
	mark := &sessionsv1.MarkRequest{Id: session.GetId(), Profile: cfg.Profile(), RequestId: fenced.request, ExpectedRevision: fenced.revision,
		ExpectedGeneration: fenced.generation}
	notSwitch := func(name string) *failure {
		return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_session_field", Param: name,
			Message: name + " must be true or false."}
	}
	for _, flag := range []struct {
		name string
		into **bool
	}{{"pinned", &mark.Pinned}, {"archived", &mark.Archived}, {"hidden", &mark.Hidden}} {
		raw, ok := body[flag.name]
		if !ok {
			continue
		}
		var value bool
		if string(raw) == "null" || json.Unmarshal(raw, &value) != nil {
			return notSwitch(flag.name)
		}
		*flag.into = &value
	}
	if raw, ok := body["unread"]; ok {
		var unread bool
		if string(raw) == "null" || json.Unmarshal(raw, &unread) != nil {
			return notSwitch("unread")
		}
		mark.Read, mark.Unread = !unread, unread
	}
	if raw, ok := body["title"]; ok {
		var text string
		if json.Unmarshal(raw, &text) != nil || strings.TrimSpace(text) == "" {
			return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_title", Param: "title",
				Message: "title must be a non-empty string."}
		}
		clean, err := sessions.SanitizeTitle(strings.TrimSpace(text))
		if err != nil {
			return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_title", Param: "title", Message: strs.Full(err.Error())}
		}
		mark.Title = &clean
	}
	var prompt *string
	if raw, ok := body["system_prompt"]; ok {
		// A null or whitespace-only prompt clears the override.
		var text string
		if json.Unmarshal(raw, &text) != nil {
			return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_system_prompt", Param: "system_prompt",
				Message: "system_prompt must be a string."}
		}
		prompt = new(strings.TrimSpace(text))
	}
	var endReason string
	if raw, ok := body["end_reason"]; ok && string(raw) != "null" {
		var reason string
		if json.Unmarshal(raw, &reason) != nil {
			return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_end_reason", Param: "end_reason",
				Message: "end_reason must be a string."}
		}
		endReason = strings.TrimSpace(reason)
	}
	marked, err := a.writer(ctx).Mark(ctx, store, session, mark, prompt, endReason)
	if err != nil {
		_, taken := errors.AsType[*sessions.TitleConflict](err)
		_, locked := errors.AsType[*sessions.BotChatLocked](err)
		if taken || locked {
			return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_title", Param: "title", Message: strs.Full(plain(err))}
		}
		return err
	}
	changed := marked.GetSession()
	sessionsserver.MarkRunning(ctx, store, cfg.Profile(), changed)
	a.sessionAnswer(w, http.StatusOK, changed)
	return nil
}

// deleteSession deletes a session lineage with optional receipted idempotency and keep_pinned checks.
// Deleting an already absent session returns already_absent: true, and sessions in other profiles return 404.
func (a *API) deleteSession(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	fenced, err := queryFences(r)
	if err != nil {
		return err
	}
	ctx, ref := r.Context(), r.PathValue("session_id")
	store, session, err := a.pathSession(r, cfg)
	if err != nil {
		if told, ok := errors.AsType[*failure](err); !ok || told.Code != "session_not_found" || store == nil {
			return err
		}
		if fenced.request == "" {
			return absent(w, ctx, store, ref, err)
		}
		// Look up the prior delete receipt using the requested ID so retries return the recorded session list.
		session = &sessionsv1.Session{Id: ref, Profile: cfg.Profile()}
		if fenced.revision == nil {
			result, ok, receiptErr := store.Runtime().MutationReceipt(ctx, a.writer(ctx).Principal, ref, fenced.request)
			if receiptErr != nil {
				return receiptErr
			}
			if ok {
				if op, _ := result["operation"].(string); op == authority.OperationDelete {
					if rev, hasRev := result["revision"].(float64); hasRev && rev >= 1 {
						fenced.revision = new(int64(rev) - 1)
					}
				}
			}
		}
	}
	gone, deleteErr := a.writer(ctx).Delete(ctx, store, session, &sessionsv1.DeleteRequest{Id: session.GetId(), Profile: cfg.Profile(),
		RequestId: fenced.request, ExpectedRevision: fenced.revision, ExpectedGeneration: fenced.generation,
		KeepPinned: Flag(r.URL.Query().Get("keep_pinned"), false)})
	if deleteErr != nil {
		// Return already_absent if the session disappeared before the delete ran and left no receipt.
		if refusal, refused := fault.Refused(deleteErr); err != nil && (errors.Is(deleteErr, sessions.ErrNotFound) ||
			refused && refusal.Reason == fault.ReasonNotFound) {
			return absent(w, ctx, store, ref, err)
		}
		return deleteErr
	}
	Write(w, http.StatusOK, map[string]any{"object": "icebath.session.deleted", "id": session.GetId(), "deleted": true, "sessions": gone.GetIds()})
	return nil
}

// absent returns already_absent when ref does not exist anywhere in the store, or forwards missed when it belongs to another profile.
func absent(w http.ResponseWriter, ctx context.Context, store sessions.Store, ref string, missed error) error {
	if _, err := store.Get(ctx, ref); !errors.Is(err, sessions.ErrNotFound) {
		return missed
	}
	Write(w, http.StatusOK, map[string]any{"object": "icebath.session.deleted", "id": ref, "deleted": false, "already_absent": true,
		"sessions": []string{}})
	return nil
}

// messageTold formats a session message for API responses.
func messageTold(session string, message *sessionsv1.Message) map[string]any {
	role := strings.ToLower(strings.TrimPrefix(message.GetRole().String(), "ROLE_"))
	out := map[string]any{"id": message.GetId(), "session_id": session, "role": role, "content": message.GetText(),
		"timestamp": stamp(message.GetTime()), "token_count": message.GetTokens(), "finish_reason": message.GetFinishReason(),
		"display_kind": message.GetDisplay()}
	if message.GetReasoning() != "" {
		out["reasoning"] = message.GetReasoning()
	}
	if message.GetShown() != "" {
		out["display_content"] = message.GetShown()
	}
	if message.GetShownReasoning() != "" {
		out["display_reasoning"] = message.GetShownReasoning()
	}
	if said := message.GetCommentary(); len(said) > 0 {
		out["display_commentary"] = said
	}
	if message.GetToolCallId() != "" {
		out["tool_call_id"], out["tool_name"] = message.GetToolCallId(), message.GetToolName()
	}
	if result := typedResult(message.GetResult()); result != nil {
		out["tool_result"] = result
	}
	if calls := message.GetToolCalls(); len(calls) > 0 {
		told := make([]any, 0, len(calls))
		for _, call := range calls {
			shown := map[string]any{"id": call.GetId(), "type": "function",
				"function": map[string]any{"name": call.GetName(), "arguments": cmp.Or(call.GetShown(), call.GetArguments())}}
			if labels := call.GetLabels(); len(labels) > 0 {
				named := make([]any, 0, len(labels))
				for _, label := range labels {
					named = append(named, map[string]any{
						"origin":        enumName(label.GetOrigin().String(), "TOOL_ORIGIN_"),
						"app":           label.GetApp(),
						"action":        label.GetAction(),
						"icon":          enumName(label.GetIcon().String(), "TOOL_ICON_"),
						"badge":         label.GetBadge(),
						"text":          label.GetText(),
						"name":          label.GetName(),
						"preview":       label.GetPreview(),
						"view_kind":     enumName(label.GetViewKind().String(), "TOOL_VIEW_KIND_"),
						"view_hint":     label.GetViewHint(),
						"group":         label.GetGroup(),
						"carries_tasks": label.GetCarriesTasks(),
						"latest_only":   label.GetLatestOnly(),
					})
				}
				shown["labels"] = named
			}
			told = append(told, shown)
		}
		out["tool_calls"] = told
	}
	if message.GetCompacted() {
		out["compacted"] = true
	}
	// Include byte/char sizes when the store truncated the message content.
	if message.GetTruncated() {
		out["content_truncated"], out["content_bytes"], out["content_chars"] = true, message.GetContentBytes(), message.GetContentChars()
	}
	// Include summarized message count on compaction rows.
	if message.GetDisplay() == "compaction" {
		out["compacted_messages"] = message.GetCompactedMessages()
	}
	// Include image MIME types and optional inline base64 data URLs.
	if media := message.GetMedia(); len(media) > 0 {
		told := make([]any, 0, len(media))
		for _, item := range media {
			image := map[string]any{"mime_type": item.GetMimeType()}
			if len(item.GetData()) > 0 {
				image["url"] = "data:" + item.GetMimeType() + ";base64," + base64.StdEncoding.EncodeToString(item.GetData())
			}
			told = append(told, image)
		}
		out["media"] = told
	}
	return out
}

// sessionMessages returns a paginated slice of visible session messages with optional ordering, lineage, and tool previews.
func (a *API) sessionMessages(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	store, session, err := a.pathSession(r, cfg)
	if err != nil {
		return err
	}
	target, err := readTarget(r, store, cfg, session)
	if err != nil {
		return err
	}
	query := r.URL.Query()
	view := sessions.Model
	if Flag(query.Get("include_compacted"), false) {
		view = sessions.Display
	}
	order := strings.ToLower(strings.TrimSpace(query.Get("order")))
	switch order {
	case "", "asc", "desc", "oldest", "latest":
	default:
		return fault.Refuse(fault.ReasonInvalidParams, "order", "The order must be asc, desc, oldest or latest.")
	}
	token := strings.TrimSpace(query.Get("before"))
	opening := order == "" && strings.TrimSpace(query.Get("limit")) == "" && token == ""
	limit, offset := counted(r, "limit", 100, 1000), counted(r, "offset", 0, 1_000_000)
	read := sessions.Read{View: view, Limit: &limit, Offset: offset, Latest: order == "desc" || order == "latest" || Flag(query.Get("latest"), opening),
		Lineage: Flag(query.Get("include_lineage"), true)}
	if token != "" {
		before, err := sessions.DecodeCursor(token)
		if err != nil {
			return err
		}
		read.Before, read.Latest = &before, true
	}
	if read.Previews, err = previewed(r, a.registry(), cfg.Profile()); err != nil {
		return err
	}
	page, err := store.Page(r.Context(), target, read)
	if err != nil {
		return err
	}
	messages := slices.DeleteFunc(page.Messages, func(message *sessionsv1.Message) bool {
		return message.GetRemoved() || message.GetModelOnly() || message.GetDisplay() == "hidden" || message.GetRole() == sessionsv1.Role_ROLE_SYSTEM
	})
	if order == "desc" {
		slices.Reverse(messages)
	}
	data := make([]any, 0, len(messages))
	seen := a.seen(r.Context(), cfg)
	for _, message := range messages {
		data = append(data, messageTold(session.GetId(), seen(message)))
	}
	var next any
	if page.Next != nil {
		next = page.Next.Encode()
	}
	told := cmp.Or(order, map[bool]string{true: "latest", false: "oldest"}[read.Latest])
	Write(w, http.StatusOK, map[string]any{"object": "list", "session_id": session.GetId(), "profile": cfg.Profile(), "data": data,
		"pagination": map[string]any{"limit": limit, "offset": offset, "order": told, "latest": read.Latest, "returned": len(data),
			"has_more": page.More, "next_cursor": next}})
	return nil
}

// sessionMessage expands and returns a single visible message from the session's resume lineage.
func (a *API) sessionMessage(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	store, session, err := a.pathSession(r, cfg)
	if err != nil {
		return err
	}
	target, err := readTarget(r, store, cfg, session)
	if err != nil {
		return err
	}
	id, _, err := wholeNumber(r.PathValue("message"), "message")
	if err != nil {
		return err
	}
	message, err := store.Expand(r.Context(), target, id, true)
	if err != nil {
		return err
	}
	if message == nil {
		return fault.Refuse(fault.ReasonNotFound, "message", "Message not found in session transcript.")
	}
	Write(w, http.StatusOK, map[string]any{"object": "icebath.session.message", "session_id": session.GetId(), "profile": cfg.Profile(),
		"message": messageTold(session.GetId(), a.seen(r.Context(), cfg)(message))})
	return nil
}

// sessionTimeline lists user prompts and compaction markers in chronological order across the resume lineage.
func (a *API) sessionTimeline(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	store, session, err := a.pathSession(r, cfg)
	if err != nil {
		return err
	}
	target, err := readTarget(r, store, cfg, session)
	if err != nil {
		return err
	}
	limit, named, err := wholeNumber(r.URL.Query().Get("limit"), "limit")
	if err != nil {
		return err
	}
	if !named {
		limit = sessions.TimelineLimit
	}
	after, _, err := wholeNumber(r.URL.Query().Get("after_row_id"), "after_row_id")
	if err != nil {
		return err
	}
	timeline, err := store.Timeline(r.Context(), target, int(max(min(limit, math.MaxInt32), math.MinInt32)), after)
	if err != nil {
		return err
	}
	entries := make([]any, 0, len(timeline.Entries))
	for _, entry := range timeline.Entries {
		entries = append(entries, map[string]any{"row_id": entry.Message, "session_id": entry.Session,
			"role": strings.ToLower(strings.TrimPrefix(entry.Role.String(), "ROLE_")), "preview": entry.Preview,
			"timestamp": stamp(timestamppb.New(entry.Time)), "display_kind": entry.Display, "summary": entry.Summary, "slot": entry.Slot})
	}
	var next any
	if timeline.Next != 0 {
		next = timeline.Next
	}
	Write(w, http.StatusOK, map[string]any{"object": "icebath.session.timeline", "session_id": session.GetId(), "profile": cfg.Profile(),
		"entries": entries, "pagination": map[string]any{"limit": timeline.Limit, "after_row_id": timeline.After, "returned": timeline.Returned,
			"total": timeline.Total, "has_more": timeline.More, "next_cursor": next}})
	return nil
}

// sessionPromptPage returns the page of visible messages starting at a given timeline prompt row ID.
func (a *API) sessionPromptPage(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	store, session, err := a.pathSession(r, cfg)
	if err != nil {
		return err
	}
	target, err := readTarget(r, store, cfg, session)
	if err != nil {
		return err
	}
	message, _, err := wholeNumber(r.PathValue("message"), "message")
	if err != nil {
		return err
	}
	limit, named, err := wholeNumber(r.URL.Query().Get("limit"), "limit")
	if err != nil {
		return err
	}
	if !named {
		limit = sessions.JumpLimit
	}
	previews, err := previewed(r, a.registry(), cfg.Profile())
	if err != nil {
		return err
	}
	page, err := store.Jump(r.Context(), target, message, int(max(min(limit, math.MaxInt32), math.MinInt32)), previews)
	if err != nil {
		return err
	}
	if page == nil {
		return fault.Refuse(fault.ReasonNotFound, "message", "Prompt not found in session transcript.")
	}
	data := make([]any, 0, len(page.Messages))
	seen := a.seen(r.Context(), cfg)
	for _, m := range page.Messages {
		data = append(data, messageTold(session.GetId(), seen(m)))
	}
	var next any
	if page.Next != nil {
		next = page.Next.Encode()
	}
	Write(w, http.StatusOK, map[string]any{"object": "list", "session_id": session.GetId(), "profile": cfg.Profile(), "data": data,
		"pagination": map[string]any{"row_id": page.Message, "limit": page.Limit, "returned": page.Returned, "order": "oldest",
			"offset": page.Offset, "total": page.Total, "has_older": page.Older, "has_newer": page.Newer, "next_cursor": next}})
	return nil
}

// sessionTranscript returns stored transcript pages with compaction rows, cursor polling, and optional inline images.
func (a *API) sessionTranscript(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	store, session, err := a.pathSession(r, cfg)
	if err != nil {
		return err
	}
	query := r.URL.Query()
	order := strings.ToLower(strings.TrimSpace(query.Get("order")))
	switch order {
	case "", "oldest", "latest":
	default:
		return fault.Refuse(fault.ReasonInvalidParams, "order", "order must be one of: oldest, latest")
	}
	limit, named, err := wholeNumber(query.Get("limit"), "limit")
	if err != nil {
		return err
	}
	// Reject explicit limits below 1 because 0 means unset in the store RPC.
	if named && limit < 1 {
		return fault.Refuse(fault.ReasonInvalidParams, "limit", "limit must be between 1 and 500.")
	}
	page, err := sessionsserver.StoredPage(r.Context(), store, cfg, &sessionsv1.StoredRequest{Id: session.GetId(), Profile: cfg.Profile(),
		Cursor: strings.TrimSpace(query.Get("cursor")), Limit: int32(min(limit, math.MaxInt32)), Latest: order == "latest",
		InlineImages: Flag(query.Get("inline_images"), false)}, a.seen(r.Context(), cfg))
	if err != nil {
		return notThere(err, session.GetId())
	}
	rows := make([]any, 0, len(page.GetMessages()))
	for _, message := range page.GetMessages() {
		row := messageTold(session.GetId(), message)
		row["row_kind"] = "message"
		if message.GetDisplay() == "compaction" {
			row["row_kind"] = "compaction"
		}
		rows = append(rows, row)
	}
	var next any
	if cursor := page.GetNextCursor(); cursor != "" {
		next = cursor
	}
	Write(w, http.StatusOK, map[string]any{"object": "icebath.session.transcript", "session_id": session.GetId(), "profile": cfg.Profile(),
		"rows": rows, "next_cursor": next, "reset": page.GetRestarted(), "has_more": page.GetHasMore(), "revision": page.GetRevision()})
	return nil
}

// forkSession branches a session at an optional before_message_id cutoff, supporting receipted retries.
func (a *API) forkSession(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	store, session, err := a.pathSession(r, cfg)
	if err != nil {
		return err
	}
	var body struct {
		Title      string `json:"title"`
		Before     int64  `json:"before_message_id"`
		Request    string `json:"request_id"`
		Revision   *int64 `json:"expected_revision"`
		Generation *int64 `json:"expected_generation"`
	}
	if err := Optional(w, r, &body); err != nil {
		return err
	}
	fenced := fences{request: strings.TrimSpace(body.Request), revision: body.Revision, generation: body.Generation}
	if err := fenced.check(); err != nil {
		return err
	}
	ctx := r.Context()
	branch, err := a.writer(ctx).Branch(ctx, store, session, &sessionsv1.BranchRequest{Id: session.GetId(), Title: strings.TrimSpace(body.Title),
		Before: body.Before, Profile: cfg.Profile(), Source: Source, RequestId: fenced.request, ExpectedRevision: fenced.revision,
		ExpectedGeneration: fenced.generation})
	if err != nil {
		return err
	}
	// Refresh running state on the forked session in case a replayed receipt returns an already-active fork.
	sessionsserver.MarkRunning(ctx, store, cfg.Profile(), branch.GetSession())
	a.sessionAnswer(w, http.StatusCreated, branch.GetSession())
	return nil
}

// sessionChatRequest is the JSON request body for session chat endpoints.
type sessionChatRequest struct {
	Message      json.RawMessage `json:"message"`
	Input        json.RawMessage `json:"input"`
	System       string          `json:"system_message"`
	Instructions string          `json:"instructions"`
	Model        string          `json:"model"`
	Provider     string          `json:"provider"`
	Author       json.RawMessage `json:"author"`
}

// sessionAsk validates and extracts the asking parameters for a session chat request.
func (a *API) sessionAsk(w http.ResponseWriter, r *http.Request, cfg *config.Config) (*sessionsv1.Session, asking, string, error) {
	_, session, err := a.pathSession(r, cfg)
	if err != nil {
		return nil, asking{}, "", err
	}
	var whole json.RawMessage
	if err := Decode(w, r, &whole); err != nil {
		return nil, asking{}, "", err
	}
	var body sessionChatRequest
	if err := json.Unmarshal(whole, &body); err != nil {
		return nil, asking{}, "", unshaped()
	}
	tuning, err := tuned(whole)
	if err != nil {
		return nil, asking{}, "", err
	}
	author, err := authorOf(body.Author)
	if err != nil {
		return nil, asking{}, "", err
	}
	raw := body.Message
	if len(raw) == 0 {
		raw = body.Input
	}
	read, err := a.content(r.Context(), cfg, raw, false)
	if err != nil {
		return nil, asking{}, "", err
	}
	if !read.visible() {
		return nil, asking{}, "", &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_message",
			Message: "Message content cannot be empty."}
	}
	model := strs.Filled(strings.TrimSpace(body.Model), session.GetModel(), modelName(cfg))
	route := a.route(cfg, body.Model, body.Provider, true)
	// The Bot Session refuses what the request itself sets beyond its message, before the session's lock and prompt fill in.
	refusable := botFields(route, strs.Filled(body.System, body.Instructions), tuning, false, false)
	held := a.held(session)
	tuning.effort = strs.Filled(tuning.effort, route.Effort, held.Effort)
	tuning.speed = strs.Filled(tuning.speed, route.Speed, held.Speed)
	ask := asking{session: session.GetId(), text: strs.Filled(strings.TrimSpace(read.text), lookAt), media: read.media,
		system: strings.TrimSpace(strs.Filled(body.System, body.Instructions, sessionPrompt(session))),
		route:  route, model: model, tuning: tuning, author: author, pinned: held.Provider != "" || held.Model != "", botless: refusable}
	return session, ask, strings.TrimSpace(read.text), nil
}

// held returns the session's active model and option overrides, if an Agent is registered.
func (a *API) held(session *sessionsv1.Session) Hold {
	agent, ok := capability[Agent](&a.Registry)
	if !ok {
		return Hold{}
	}
	return agent.Held(session)
}

// runtime returns the session's current provider and model for chat response metadata.
func (a *API) runtime(ctx context.Context, cfg *config.Config, session string) map[string]any {
	out := map[string]any{"provider": "", "model": ""}
	if store, err := a.runner.Store(cfg); err == nil {
		if kept, err := store.Get(ctx, session); err == nil {
			out["provider"], out["model"] = kept.GetProvider(), kept.GetModel()
		}
	}
	return out
}

// sessionChat runs a turn in the target session and returns the completed response.
func (a *API) sessionChat(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	session, ask, _, err := a.sessionAsk(w, r, cfg)
	if err != nil {
		return err
	}
	if answered, err := a.botAnswer(w, r, cfg, session, ask); answered || err != nil {
		return err
	}
	defer a.attend()()
	ask.unattended, ask.whole = true, true
	ctx := r.Context()
	t, err := a.begin(ctx, cfg, ask)
	if err != nil {
		return err
	}
	reply := t.wait(ctx)
	if reply.Unstarted {
		return draining()
	}
	reason, completed := finished(reply)
	text := a.inlined(cfg, reply.Text)
	effective := strs.Filled(reply.Session, session.GetId())
	w.Header().Set(sessionHeader, effective)
	if text == "" && !completed {
		return &failure{Status: http.StatusBadGateway, Kind: serverError, Code: strs.Filled(map[bool]string{true: "cancelled"}[reason == "cancelled"],
			"agent_incomplete"), Message: strs.Filled(reply.Failure, noAnswer)}
	}
	status := "completed"
	if !completed {
		status = "incomplete"
	}
	used := t.used(context.WithoutCancel(ctx))
	message := map[string]any{"role": "assistant", "content": text}
	if thought := t.thought(); thought != "" {
		message["reasoning_content"] = thought
	}
	Write(w, http.StatusOK, map[string]any{"object": "icebath.session.chat.completion", "status": status, "session_id": effective,
		"message": message,
		"usage":   map[string]any{"input_tokens": used.Input, "output_tokens": used.Output, "total_tokens": used.Input + used.Output},
		"runtime": a.runtime(context.WithoutCancel(ctx), cfg, effective), "error": reply.Failure})
	return nil
}

// sessionChatStream runs a turn in the target session and streams SSE events.
func (a *API) sessionChatStream(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	session, ask, said, err := a.sessionAsk(w, r, cfg)
	if err != nil {
		return err
	}
	if answered, err := a.botStream(w, r, cfg, session, ask, said); answered || err != nil {
		return err
	}
	defer a.attend()()
	ctx := r.Context()
	t, err := a.begin(ctx, cfg, ask)
	if err != nil {
		return err
	}
	out := events(w, map[string]string{sessionHeader: session.GetId()})
	message := "msg_" + strs.Random(12)
	out.send("run.started", map[string]any{"run_id": t.tracked.id, "session_id": session.GetId(),
		"user_message": map[string]any{"role": "user", "content": said}})
	out.send("message.started", map[string]any{"message": map[string]any{"id": message, "role": "assistant"}})
	var turned []any
	seen := a.seen(ctx, cfg)
	for {
		taken, over, err := t.steps.next(ctx, keepalive)
		if err != nil {
			t.stop()
			return nil
		}
		if over {
			break
		}
		if len(taken) == 0 && !out.beat() {
			t.stop()
			return nil
		}
		for _, step := range taken {
			switch {
			case step.Delta != "":
				out.send("assistant.delta", map[string]any{"message_id": message, "delta": step.Delta})
			case step.Reasoning != "":
				out.send("assistant.reasoning", map[string]any{"message_id": message, "delta": step.Reasoning})
			case step.Restart:
				out.send("assistant.restart", map[string]any{"message_id": message})
			case step.Prompted && len(step.Approvals) > 0:
				out.send(approvalEvent, approvalsOf(t.tracked.id, step.Approvals))
			case step.Progress != nil:
				out.send("tool.progress", map[string]any{"message_id": message, "tool_name": step.Progress.Tool, "delta": step.Progress.Message})
			case step.Message != nil:
				said := seen(step.Message)
				turned = append(turned, messageTold(session.GetId(), said))
				switch said.GetRole() {
				case sessionsv1.Role_ROLE_ASSISTANT:
					// Emit model commentary alongside reasoning if any was produced before tool calls.
					for _, note := range said.GetCommentary() {
						out.send("assistant.commentary", map[string]any{"message_id": message, "text": note, "already_streamed": false})
					}
					if text := strings.TrimSpace(cmp.Or(said.GetShown(), said.GetText())); text != "" && len(said.GetToolCalls()) > 0 &&
						len(step.Message.GetCommentary()) == 0 {
						out.send("assistant.commentary", map[string]any{"message_id": message, "text": text, "already_streamed": true})
					}
					var index *toolIndex
					if len(said.GetToolCalls()) > 0 {
						index = a.indexTools()
					}
					for _, call := range said.GetToolCalls() {
						// Unwrap tool_search proxy calls to report the underlying tool.
						call = tools.Shown(call)
						arguments := cmp.Or(call.GetShown(), call.GetArguments())
						info := a.shownTool(ctx, index, call.GetName(), arguments)
						out.send("tool.started", map[string]any{
							"message_id":   message,
							"tool_name":    call.GetName(),
							"tool_call_id": call.GetId(),
							"title":        info.title,
							"preview":      info.label,
							"emoji":        info.emoji,
							"icon":         info.icon,
							"badge":        info.badge,
							"view_kind":    info.viewKind,
							"view_hint":    info.viewHint,
							"origin":       info.origin,
							"group":        info.group,
							"args":         arguments,
						})
					}
				case sessionsv1.Role_ROLE_TOOL:
					// A failed tool call is its own event, so a client marks it failed without reading a flag.
					name := "tool.completed"
					if step.Message.GetFailed() {
						name = "tool.failed"
					}
					done := map[string]any{"message_id": message, "tool_name": step.Message.GetToolName(),
						"tool_call_id": step.Message.GetToolCallId(), "failed": step.Message.GetFailed()}
					// The event carries the result typed as the stored message is, so a client shows it without reading the transcript.
					if result := typedResult(said.GetResult()); result != nil {
						done["tool_result"] = result
					}
					out.send(name, done)
				}
			}
		}
	}
	reply := t.reply()
	effective := strs.Filled(reply.Session, session.GetId())
	reason, completed := finished(reply)
	text := a.inlined(cfg, reply.Text)
	status, fields := runCompleted, map[string]any{"session_id": effective, "message_id": message, "completed": completed,
		"partial": !completed && text != "", "interrupted": reason == "cancelled"}
	switch {
	case reason == "cancelled":
		status = runCancelled
	case !completed:
		status = runFailed
	}
	if reply.Failure != "" {
		out.send("error", map[string]any{"message": reply.Failure})
	}
	ended := map[string]any{"content": text, "runtime": a.runtime(context.WithoutCancel(ctx), cfg, effective)}
	for key, value := range fields {
		ended[key] = value
	}
	out.send("assistant.completed", ended)
	used := t.used(context.WithoutCancel(ctx))
	fields["messages"] = turned
	fields["usage"] = map[string]any{"input_tokens": used.Input, "output_tokens": used.Output, "total_tokens": used.Input + used.Output}
	out.send("run."+status, fields)
	out.send("done", map[string]any{})
	return nil
}

// hold resolves the model route and source for locking a session, or clears the lock when matching the agent name or empty.
func (a *API) hold(cfg *config.Config, model, provider string) (modelRoute, string, error) {
	model, provider = strings.TrimSpace(model), strings.TrimSpace(provider)
	if model == "" && provider == "" || agentNamed(cfg, model) && provider == "" {
		return modelRoute{}, "global", nil
	}
	route := a.route(cfg, model, provider, true)
	if route == (modelRoute{}) {
		return modelRoute{}, "", &failure{Status: http.StatusConflict, Kind: invalidRequest, Code: "model_lock_unavailable",
			Message: "Cannot lock session to " + strs.Filled(model, provider) + ": no matching model route or mixture preset is configured."}
	}
	source := "request"
	if _, routes := modelRoutes(cfg); routes[model] != (modelRoute{}) {
		source = "model_route"
	}
	return route, source, nil
}

// sessionModel locks a session to a model route or clears the lock when the profile agent name is passed.
func (a *API) sessionModel(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	_, session, err := a.pathSession(r, cfg)
	if err != nil {
		return err
	}
	var raw json.RawMessage
	if err := Decode(w, r, &raw); err != nil {
		return err
	}
	var body struct {
		Model    string `json:"model"`
		Provider string `json:"provider"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return unshaped()
	}
	if strings.TrimSpace(body.Model) == "" && strings.TrimSpace(body.Provider) == "" {
		return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "missing_model", Param: "model",
			Message: "Request is missing model. Specify a model to lock or the agent name to clear the lock."}
	}
	held, source, err := a.hold(cfg, body.Model, body.Provider)
	if err != nil {
		return err
	}
	// Apply explicit reasoning effort and speed overrides on top of the resolved route.
	tuning, err := tuned(raw)
	if err != nil {
		return err
	}
	if held != (modelRoute{}) {
		held.Effort, held.Speed = strs.Filled(tuning.effort, held.Effort), strs.Filled(tuning.speed, held.Speed)
	}
	if err := a.holding(r.Context(), session.GetId(), held); err != nil {
		return err
	}
	Write(w, http.StatusOK, map[string]any{"object": "icebath.session.model_lock", "session_id": session.GetId(),
		"runtime": map[string]any{"provider": held.Provider, "model": held.Model, "reasoning_effort": held.Effort, "service_tier": held.Speed,
			"route_source": source},
		"locked_at": time.Now().Unix()})
	return nil
}
