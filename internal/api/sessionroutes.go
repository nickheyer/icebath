package api

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsserver "github.com/nickheyer/icebath/v2/internal/sessions/server"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What programs do with the sessions of a profile: list them, make, read, change, delete and branch one, read what was said in it,
// and have the agent answer a message in it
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

// Seconds since 1970 of a time a session keeps, nil for one it has none of
func stamp(at *timestamppb.Timestamp) any {
	if at == nil || at.AsTime().IsZero() || at.AsTime().Unix() <= 0 {
		return nil
	}
	return float64(at.AsTime().UnixMilli()) / 1000
}

// Every field a usage row can tell, under the name the usage dashboard gives it: a sum or average over no value is null, and so is a time
// of last use the store does not know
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

// Tells what the sessions of the profile used over the last days, 30 unless the request asks for 1 to 365, as the usage dashboard reads
// it: by day, by model, in total, by model and provider from the session counters and from the model call records, and by helper task.
// With model_rows_only the totals count only the sessions with a model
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
	// Each read under the name of its list, with the fields its rows tell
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

// A session as programs are told it: the model is the one it is held to, otherwise the one that answered in it last. The runtime revision
// and generation are what a program sends back as expected_revision and expected_generation with a change it makes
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

// Answers with one session
func (a *API) sessionAnswer(w http.ResponseWriter, status int, session *sessionsv1.Session) {
	Write(w, status, map[string]any{"object": "icebath.session", "session": a.sessionTold(session)})
}

// A number of the query of a request that is zero or more, the default for one that is none, and at most the most it may be
func counted(r *http.Request, name string, otherwise, most int) int {
	n, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get(name)))
	if err != nil || n < 0 {
		return otherwise
	}
	return min(n, most)
}

// The tool registry of the API, nil for an API served without tools
func (a *API) registry() *tools.Registry {
	if a.tools == nil {
		return nil
	}
	return &a.tools.Registry
}

// show returns message with hidden tool call arguments redacted when a tool registry is attached.
func (a *API) show(cfg *config.Config, message *sessionsv1.Message) *sessionsv1.Message {
	if registry := a.registry(); registry != nil && message != nil {
		return registry.Show(cfg, message)
	}
	return message
}

// seen returns what a program reading what was said in a session of the profile of cfg is told of each message: the message with the
// notes the model wrote between steps shown as the session service shows them, and its hidden tool call arguments redacted
func (a *API) seen(cfg *config.Config) func(*sessionsv1.Message) *sessionsv1.Message {
	project := sessionsserver.Projection(cfg, a.sessions)
	return func(message *sessionsv1.Message) *sessionsv1.Message {
		return a.show(cfg, project(message))
	}
}

// The previews a request asks for with tool_preview_chars, nil when it names none. A length that is not a whole number is refused, and
// the store refuses one that is not positive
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

// A whole number the query or path names, false when it names none, and an invalid_params refusal of the name when it is no number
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

// The session of a request is not there for the program when the store finds it in no transcript the profile may read, the same as one it
// does not have at all
func notThere(err error, ref string) error {
	if errors.Is(err, sessions.ErrNotFound) {
		return missing("session_not_found", "There is no session %s.", ref)
	}
	return err
}

// The session whose rows a read of what was said in the session reads, as the session service picks it: the current transcript of its
// creation receipt, otherwise the session a resume of it loads
func readTarget(r *http.Request, store sessions.Store, cfg *config.Config, session *sessionsv1.Session) (string, error) {
	target, err := sessionsserver.ReadTarget(r.Context(), store, cfg.Profile(), session.GetId())
	return target, notThere(err, session.GetId())
}

// The writer of the receipted changes a request makes to sessions: the API client of the key the request came with, the principal its
// messages are admitted for too, so the same change sent again by the same client answers from its receipt
func (a *API) writer(ctx context.Context) sessionsserver.Writer {
	return sessionsserver.Writer{Principal: authority.PrincipalAPI.With(server.KeyID(ctx)), Sessions: a.sessions}
}

// The fences a program sends with a change of a session: the request id it sends the same change again under, and the runtime revision and
// generation of the session it read, nil for those it sent none of. The session service takes the session's own counters for those, and
// a new request id when the program sent none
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

// The fences of the query of a request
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

// The fences of the fields of a request body. A request id that is not text and a counter that is not a whole number are refused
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

// The session of the profile the path of a request names, with the store it is kept in
func (a *API) pathSession(r *http.Request, cfg *config.Config) (sessions.Store, *sessionsv1.Session, error) {
	store, err := a.runner.Store(cfg)
	if err != nil {
		return nil, nil, err
	}
	session, err := a.resolve(r.Context(), cfg, store, r.PathValue("session_id"))
	return store, session, err
}

// Lists the sessions of the profile, those last active first
func (a *API) listSessions(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	store, err := a.runner.Store(cfg)
	if err != nil {
		return err
	}
	query := r.URL.Query()
	limit, offset := counted(r, "limit", 50, 200), counted(r, "offset", 0, 1_000_000)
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
	// A session in whose conversation a turn of a live process runs now is told as running one, as the session service lists it
	sessionsserver.MarkRunning(r.Context(), store, cfg.Profile(), listed...)
	data := make([]any, 0, len(listed))
	for _, session := range listed {
		data = append(data, a.sessionTold(session))
	}
	Write(w, http.StatusOK, map[string]any{"object": "list", "data": data, "limit": limit, "offset": offset, "has_more": more})
	return nil
}

// Key of a session's settings that holds what the agent is told for every answer in the session, as the program that made it set it
const promptKey = "api_system_prompt"

// What the agent is told for every answer in the session, nothing for a session no program set it for
func sessionPrompt(session *sessionsv1.Session) string {
	var held map[string]any
	if json.Unmarshal([]byte(session.GetModelConfig()), &held) != nil {
		return ""
	}
	prompt, _ := held[promptKey].(string)
	return prompt
}

// Ids a program may give a session it makes: a word with nothing in it that could name a file elsewhere or break a header
var sessionID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,255}$`)

// createSession creates a session in the profile for a program to chat with the agent. It uses the id, title, folder, model and system
// prompt from the request when the request sets them.
func (a *API) createSession(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	var body map[string]json.RawMessage
	if r.ContentLength != 0 {
		if err := Decode(w, r, &body); err != nil {
			return err
		}
	}
	// A field that is there says something, of the kind the field takes
	text := func(name, code string) (string, error) {
		raw, ok := body[name]
		if !ok || string(raw) == "null" {
			return "", nil
		}
		var value string
		if json.Unmarshal(raw, &value) != nil {
			return "", &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: code, Param: name,
				Message: "The request's " + name + " is not a string. Send it as a string."}
		}
		return value, nil
	}
	fields := map[string]string{}
	for name, code := range map[string]string{"id": "invalid_session_id", "session_id": "invalid_session_id", "title": "invalid_title",
		"system_prompt": "invalid_system_prompt", "directory": "invalid_directory", "model": "invalid_model", "provider": "invalid_provider",
		"user_id": "invalid_user_id"} {
		value, err := text(name, code)
		if err != nil {
			return err
		}
		fields[name] = strings.TrimSpace(value)
	}
	store, err := a.runner.Store(cfg)
	if err != nil {
		return err
	}
	ctx := r.Context()
	id := strs.Filled(fields["id"], fields["session_id"])
	if id != "" {
		if !sessionID.MatchString(id) {
			return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_session_id",
				Message: "The id is none a session may have. Send up to 256 letters, digits, dots, colons, dashes or underscores, starting " +
					"with a letter or a digit."}
		}
		if _, err := store.Get(ctx, id); err == nil {
			return claimed(id)
		}
	}
	title, err := sessions.SanitizeTitle(fields["title"])
	if err != nil {
		return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_title", Message: err.Error()}
	}
	if title != "" {
		if title, err = store.NextTitle(ctx, cfg.Profile(), title); err != nil {
			return err
		}
	}
	dir := fields["directory"]
	if dir == "" {
		if dir, err = a.sessions.Folder(cfg); err != nil {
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
	if options, ok := body["model_options"]; ok && held != (modelRoute{}) {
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
		// Another request made a session under the id meanwhile
		if _, there := store.Get(ctx, id); id != "" && there == nil {
			return claimed(id)
		}
		return err
	}
	// A session made for a model is held to it from the first answer on, and is not made at all when it can't be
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

// Told a program that makes a session under an id another session has
func claimed(id string) *failure {
	return &failure{Status: http.StatusConflict, Kind: invalidRequest, Code: "session_exists",
		Message: "There is a session " + id + " already. Make the session under another id, or none."}
}

// Has the agent hold the session to the model, or let go of the hold for no model: every later answer in the session comes from it
func (a *API) holding(ctx context.Context, session string, held modelRoute) error {
	agent, err := a.agent()
	if err != nil {
		return err
	}
	if err := agent.Hold(ctx, session, Hold{Provider: held.Provider, Model: held.Model, Effort: held.Effort, Speed: held.Speed}); err != nil {
		return &failure{Status: http.StatusConflict, Kind: invalidRequest, Code: "model_lock_unavailable",
			Message: "The session can't be held to the model. " + strs.Full(err.Error())}
	}
	return nil
}

// Tells one session
func (a *API) getSession(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	store, session, err := a.pathSession(r, cfg)
	if err != nil {
		return err
	}
	sessionsserver.MarkRunning(r.Context(), store, cfg.Profile(), session)
	a.sessionAnswer(w, http.StatusOK, session)
	return nil
}

// Changes what a program may change of a session: its title, whether it is pinned, archived or hidden, whether it was read, and that it
// ended. The title and the marks are one receipted change of the session under the request id, the revision and the generation the
// request sends, so the same change sent again answers from its receipt, and a change of a session that moved past the revision it names
// is refused with revision_conflict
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
			Message: "A program can't change " + strs.And(unknown) + " of a session. It changes " + strs.And(allowed) + "."}
	}
	fenced, err := bodyFences(body)
	if err != nil {
		return err
	}
	ctx := r.Context()
	mark := &sessionsv1.MarkRequest{Id: session.GetId(), Profile: cfg.Profile(), RequestId: fenced.request, ExpectedRevision: fenced.revision,
		ExpectedGeneration: fenced.generation}
	// A switch of the session is true or false, which is told for each that is neither
	notSwitch := func(name string) *failure {
		return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_session_field", Param: name,
			Message: "The " + name + " of the request is neither true nor false. Send one of them."}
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
		if json.Unmarshal(raw, &value) != nil {
			return notSwitch(flag.name)
		}
		*flag.into = &value
	}
	if raw, ok := body["unread"]; ok {
		var unread bool
		if json.Unmarshal(raw, &unread) != nil {
			return notSwitch("unread")
		}
		mark.Read, mark.Unread = !unread, unread
	}
	var title *string
	if raw, ok := body["title"]; ok {
		var text string
		if json.Unmarshal(raw, &text) != nil || strings.TrimSpace(text) == "" {
			return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_title", Param: "title",
				Message: "The title of the request says nothing. Send the title as text."}
		}
		clean, err := sessions.SanitizeTitle(strings.TrimSpace(text))
		if err != nil {
			return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_title", Param: "title", Message: strs.Full(err.Error())}
		}
		title = &clean
	}
	if _, err := a.writer(ctx).Mark(ctx, store, session, mark, title); err != nil {
		// A title another session holds, or the title of a bot's Bot Session, is a title the program can't give
		_, taken := errors.AsType[*sessions.TitleConflict](err)
		_, locked := errors.AsType[*sessions.BotChatLocked](err)
		if taken || locked {
			return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_title", Param: "title", Message: strs.Full(plain(err))}
		}
		return err
	}
	if raw, ok := body["system_prompt"]; ok {
		// Nothing, or text that says nothing, has the agent told nothing more in the session
		var prompt *string
		if json.Unmarshal(raw, &prompt) != nil {
			return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_system_prompt", Param: "system_prompt",
				Message: "The request's system_prompt is not a string. Send it as a string."}
		}
		var value any
		if prompt != nil && strings.TrimSpace(*prompt) != "" {
			value = strings.TrimSpace(*prompt)
		}
		if err := store.Update(ctx, session.GetId(), sessions.Change{ModelConfig: map[string]any{promptKey: value}}); err != nil {
			return err
		}
	}
	if raw, ok := body["end_reason"]; ok {
		var reason string
		if json.Unmarshal(raw, &reason) == nil && strings.TrimSpace(reason) != "" {
			if err := store.End(ctx, session.GetId(), strings.TrimSpace(reason)); err != nil {
				return err
			}
		}
	}
	changed, err := store.Get(ctx, session.GetId())
	if err != nil {
		return err
	}
	sessionsserver.MarkRunning(ctx, store, cfg.Profile(), changed)
	a.sessionAnswer(w, http.StatusOK, changed)
	return nil
}

// Deletes a session, with the sessions it continued and those its agent delegated to, as one receipted change under the request id, the
// revision and the generation the query sends. With keep_pinned, a pinned session among them refuses the delete with session_pinned and
// nothing is removed. The same delete sent again under its request id answers from its receipt, also once the session is gone, and a
// delete of a session the store does not have at all is done already: it answers already_absent, so a program that took the session off
// its list never puts it back (upstream delete_session_endpoint). A session of another profile is not found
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
		// The receipt of a delete is kept under the id the program named, so a delete sent again after it removed the session still finds it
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
		// A session gone with no receipt of this delete is answered as one that was never asked about
		if refusal, refused := fault.Refused(deleteErr); err != nil && (errors.Is(deleteErr, sessions.ErrNotFound) ||
			refused && refusal.Reason == fault.ReasonNotFound) {
			return absent(w, ctx, store, ref, err)
		}
		return deleteErr
	}
	Write(w, http.StatusOK, map[string]any{"object": "icebath.session.deleted", "id": session.GetId(), "deleted": true, "sessions": gone.GetIds()})
	return nil
}

// absent answers a delete of a session the store does not have at all as done already, and passes on missed, the not found of the
// profile, for a session the store has on another profile or can't read
func absent(w http.ResponseWriter, ctx context.Context, store sessions.Store, ref string, missed error) error {
	if _, err := store.Get(ctx, ref); !errors.Is(err, sessions.ErrNotFound) {
		return missed
	}
	Write(w, http.StatusOK, map[string]any{"object": "icebath.session.deleted", "id": ref, "deleted": false, "already_absent": true,
		"sessions": []string{}})
	return nil
}

// A message of a session as programs are told it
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
	if calls := message.GetToolCalls(); len(calls) > 0 {
		told := make([]any, 0, len(calls))
		for _, call := range calls {
			told = append(told, map[string]any{"id": call.GetId(), "type": "function",
				"function": map[string]any{"name": call.GetName(), "arguments": cmp.Or(call.GetShown(), call.GetArguments())}})
		}
		out["tool_calls"] = told
	}
	if message.GetCompacted() {
		out["compacted"] = true
	}
	// A message the store read cut short says so, with the size of its whole content in bytes and in characters
	if message.GetTruncated() {
		out["content_truncated"], out["content_bytes"], out["content_chars"] = true, message.GetContentBytes(), message.GetContentChars()
	}
	// A compaction handoff row of a stored read names how many messages it summarized
	if message.GetDisplay() == "compaction" {
		out["compacted_messages"] = message.GetCompactedMessages()
	}
	// Each image the message shows is told by its type, with a data URL of its bytes when the read kept them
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

// Tells what was said in a session, a page at a time, read from the session a resume of it loads: the shown messages with
// include_compacted, else the active ones, across the compression lineage unless include_lineage is false. order desc or latest, latest,
// and a before cursor page back from the newest end, and so does a request that names no order, no limit and no cursor, as a reader
// opening the conversation shows it; desc lists the page newest first, every other page is oldest first. A page from the newest end that
// left older messages gives next_cursor for the page before it. tool_preview_chars cuts long tool results to previews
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
	seen := a.seen(cfg)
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

// One shown message of a session with its whole content, found across its resume lineage, such as a tool result a page cut to its
// preview. A message the transcript does not show is not found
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
		return fault.Refuse(fault.ReasonNotFound, "message", "The transcript of the session shows no message with that id.")
	}
	Write(w, http.StatusOK, map[string]any{"object": "icebath.session.message", "session_id": session.GetId(), "profile": cfg.Profile(),
		"message": messageTold(session.GetId(), a.seen(cfg)(message))})
	return nil
}

// Lists the prompts a person sent in a session and the sessions it continues, oldest first, read from the session a resume of it loads:
// limit, 500 unless given, after after_row_id, the next_cursor of the page before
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

// The page of shown messages that starts at one prompt of a session, a row_id of its timeline: limit, 120 unless given, with long tool
// results cut to tool_preview_chars. next_cursor is the before cursor of the /messages page of the display view right before the prompt.
// A message that is not a shown prompt of the conversation is not found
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
		return fault.Refuse(fault.ReasonNotFound, "message", "No prompt the conversation shows has that id.")
	}
	data := make([]any, 0, len(page.Messages))
	seen := a.seen(cfg)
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

// Reads one page of what was said in a session as it is stored, without the agent: the shown messages of the conversation, each compaction
// handoff as a row of its own, row_kind compaction, right before the message that holds it, and before them the calls of tool results on
// the page whose calls are on an earlier page. order oldest, the default, polls forward from cursor and always gives next_cursor, so a
// reader that caught up polls on with it and reads what was appended since; reset tells that the read started over from the first page,
// because the transcript changed other than by appends or the cursor no longer fits. order latest pages back from the newest message and
// gives no next_cursor past the oldest page. A page holds limit rows, 100 unless given and 1 to 500, and at most two MiB. Images keep
// their type and drop their bytes, which /messages/{message} reads whole, unless inline_images asks for them on the page. A compaction row
// names the count of messages it summarized as compacted_messages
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
	// A limit the program names is 1 at least, since 0 is the store's word for none; one past 500 the session service refuses
	if named && limit < 1 {
		return fault.Refuse(fault.ReasonInvalidParams, "limit", "A page holds 1 to 500 rows.")
	}
	page, err := sessionsserver.StoredPage(r.Context(), store, cfg, &sessionsv1.StoredRequest{Id: session.GetId(), Profile: cfg.Profile(),
		Cursor: strings.TrimSpace(query.Get("cursor")), Limit: int32(min(limit, math.MaxInt32)), Latest: order == "latest",
		InlineImages: Flag(query.Get("inline_images"), false)}, a.seen(cfg))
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

// Branches a session: the branch holds what was said so far and goes its own way from there. A branch that sends a request id is a
// receipted change of the session, which copies the active messages before before_message_id and answers the same branch when it is sent
// again, under the revision and the generation the request sends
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
	if r.ContentLength != 0 {
		if err := Decode(w, r, &body); err != nil {
			return err
		}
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
	// The same receipted fork sent again answers the copy it made before, in which a turn may run now
	sessionsserver.MarkRunning(ctx, store, cfg.Profile(), branch.GetSession())
	a.sessionAnswer(w, http.StatusCreated, branch.GetSession())
	return nil
}

// A request that has the agent answer a message in a session
type sessionChatRequest struct {
	Message      json.RawMessage `json:"message"`
	Input        json.RawMessage `json:"input"`
	System       string          `json:"system_message"`
	Instructions string          `json:"instructions"`
	Model        string          `json:"model"`
	Provider     string          `json:"provider"`
}

// What a request to answer in a session asks of the agent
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
			Message: "The request has no message that says or shows anything. Send it as message."}
	}
	model := strs.Filled(strings.TrimSpace(body.Model), session.GetModel(), modelName(cfg))
	return session, asking{session: session.GetId(), text: strs.Filled(strings.TrimSpace(read.text), lookAt),
		media: read.media, system: strings.TrimSpace(strs.Filled(body.System, body.Instructions, sessionPrompt(session))),
		route: a.route(cfg, body.Model, body.Provider), model: model, tuning: tuning}, strings.TrimSpace(read.text), nil
}

// The provider and the model a session answers with after an answer, as far as the session keeps them
func (a *API) runtime(ctx context.Context, cfg *config.Config, session string) map[string]any {
	out := map[string]any{"provider": "", "model": ""}
	if store, err := a.runner.Store(cfg); err == nil {
		if kept, err := store.Get(ctx, session); err == nil {
			out["provider"], out["model"] = kept.GetProvider(), kept.GetModel()
		}
	}
	return out
}

// Has the agent answer a message in a session, and answers with what it wrote
func (a *API) sessionChat(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	session, ask, _, err := a.sessionAsk(w, r, cfg)
	if err != nil {
		return err
	}
	ask.unattended, ask.whole = true, true
	ctx := r.Context()
	t, err := a.begin(ctx, cfg, ask)
	if err != nil {
		return err
	}
	reply := t.wait(ctx)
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

// Has the agent answer a message in a session, telling what it does as it happens
func (a *API) sessionChatStream(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	session, ask, said, err := a.sessionAsk(w, r, cfg)
	if err != nil {
		return err
	}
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
	seen := a.seen(cfg)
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
					// The notes the model wrote between steps streamed as reasoning, and stand in for the text beside them, which can be an
					// answer begun while tools are pending
					for _, note := range said.GetCommentary() {
						out.send("assistant.commentary", map[string]any{"message_id": message, "text": note, "already_streamed": false})
					}
					if text := strings.TrimSpace(cmp.Or(said.GetShown(), said.GetText())); text != "" && len(said.GetToolCalls()) > 0 &&
						len(step.Message.GetCommentary()) == 0 {
						out.send("assistant.commentary", map[string]any{"message_id": message, "text": text, "already_streamed": true})
					}
					for _, call := range step.Message.GetToolCalls() {
						// A call through tool search is told as a call of the tool it runs
						call = tools.Shown(call)
						arguments := cmp.Or(call.GetShown(), call.GetArguments())
						title, label, sign := a.shown(call.GetName(), arguments)
						out.send("tool.started", map[string]any{"message_id": message, "tool_name": call.GetName(), "tool_call_id": call.GetId(),
							"title": title, "preview": label, "emoji": sign, "args": arguments})
					}
				case sessionsv1.Role_ROLE_TOOL:
					out.send("tool.completed", map[string]any{"message_id": message, "tool_name": step.Message.GetToolName(),
						"tool_call_id": step.Message.GetToolCallId(), "failed": step.Message.GetFailed()})
				}
			}
		}
	}
	reply := t.run.Reply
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

// hold resolves the model a program asks to lock a session to, and the source of that choice. A model name from the profile maps to its
// configured model. The agent's name, or an empty model, removes the lock. Any other name is the model itself when the profile allows
// other models, and is refused otherwise, so a session is never reported as locked while the profile's model still answers in it.
func (a *API) hold(cfg *config.Config, model, provider string) (modelRoute, string, error) {
	model, provider = strings.TrimSpace(model), strings.TrimSpace(provider)
	if model == "" && provider == "" || agentNamed(cfg, model) && provider == "" {
		return modelRoute{}, "global", nil
	}
	route := a.route(cfg, model, provider)
	if route == (modelRoute{}) {
		return modelRoute{}, "", &failure{Status: http.StatusConflict, Kind: invalidRequest, Code: "model_lock_unavailable",
			Message: "The session can't be locked to " + strs.Filled(model, provider) + ": it is not one of the profile's model names, and the profile " +
				"does not allow other models. Add the name to Other model names in /settings api, or turn on Any model there."}
	}
	source := "request"
	if _, routes := modelRoutes(cfg); routes[model] != (modelRoute{}) {
		source = "model_route"
	}
	return route, source, nil
}

// Holds a session to a model: every later answer in it comes from that model, until a program names another. The name the agent goes
// by lets go of the hold, so the model of the profile answers again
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
			Message: "The request has no model. Send the model to lock the session to, or the agent's name to remove the lock."}
	}
	held, source, err := a.hold(cfg, body.Model, body.Provider)
	if err != nil {
		return err
	}
	// How hard the model thinks and how fast it answers in the session, where the request says: over what the name stands for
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
