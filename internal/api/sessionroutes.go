package api

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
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
		{Name: "session_fork", Method: http.MethodPost, Path: "/api/sessions/{session_id}/fork", Handle: a.forkSession},
		{Name: "session_chat", Method: http.MethodPost, Path: "/api/sessions/{session_id}/chat", Handle: a.sessionChat},
		{Name: "session_chat_stream", Method: http.MethodPost, Path: "/api/sessions/{session_id}/chat/stream", Handle: a.sessionChatStream},
		{Name: "session_model_lock", Method: http.MethodPost, Path: "/api/sessions/{session_id}/model", Handle: a.sessionModel},
	}
}

// Seconds since 1970 of a time a session keeps, nil for one it has none of
func stamp(at *timestamppb.Timestamp) any {
	if at == nil || at.AsTime().IsZero() || at.AsTime().Unix() <= 0 {
		return nil
	}
	return float64(at.AsTime().UnixMilli()) / 1000
}

// A session as programs are told it: the model is the one it is held to, otherwise the one that answered in it last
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
		"archived": session.GetArchived(), "hidden": session.GetHidden(), "has_system_prompt": sessionPrompt(session) != "",
		"has_model_config": held != (Hold{}), "reasoning_effort": held.Effort, "service_tier": held.Speed,
		"is_internal_child": session.GetSource() == sessions.SourceSubagent, "relation": session.GetRelation(), "status": session.GetStatus()}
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

// Makes a session for the profile, which a program then has the agent answer in: under an id of the program's own when it gives one,
// with the title, the folder, the model and what the agent is told in it as far as the program says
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
			store.Delete(ctx, session.GetId())
			return err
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
	_, session, err := a.pathSession(r, cfg)
	if err != nil {
		return err
	}
	a.sessionAnswer(w, http.StatusOK, session)
	return nil
}

// Changes what a program may change of a session: its title, whether it is pinned, archived or hidden, that it was read, and that it ended
func (a *API) patchSession(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	store, session, err := a.pathSession(r, cfg)
	if err != nil {
		return err
	}
	var body map[string]json.RawMessage
	if err := Decode(w, r, &body); err != nil {
		return err
	}
	allowed := []string{"title", "pinned", "archived", "hidden", "unread", "end_reason", "system_prompt"}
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
	ctx := r.Context()
	mark := &sessionsv1.MarkRequest{Id: session.GetId(), Profile: cfg.Profile()}
	marked := false
	// A switch of the session is true or false, which is told for each that is neither
	notSwitch := func(name string) *failure {
		return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_session_field", Param: name,
			Message: "The " + name + " of the request is neither true nor false. Send one of them."}
	}
	for name, into := range map[string]**bool{"pinned": &mark.Pinned, "archived": &mark.Archived, "hidden": &mark.Hidden} {
		raw, ok := body[name]
		if !ok {
			continue
		}
		var value bool
		if json.Unmarshal(raw, &value) != nil {
			return notSwitch(name)
		}
		*into, marked = &value, true
	}
	if raw, ok := body["unread"]; ok {
		var unread bool
		if json.Unmarshal(raw, &unread) != nil {
			return notSwitch("unread")
		}
		mark.Read, marked = !unread, marked || !unread
	}
	if raw, ok := body["title"]; ok {
		var title string
		if json.Unmarshal(raw, &title) != nil || strings.TrimSpace(title) == "" {
			return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_title", Param: "title",
				Message: "The title of the request says nothing. Send the title as text."}
		}
		if _, err := store.SetTitle(ctx, session.GetId(), strings.TrimSpace(title), sessions.TitleUser); err != nil {
			return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_title", Param: "title",
				Message: strs.Full(err.Error())}
		}
	}
	if marked {
		if _, err := store.Mark(ctx, mark); err != nil {
			return err
		}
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
	a.sessionAnswer(w, http.StatusOK, changed)
	return nil
}

// Deletes a session, with the sessions it continued and those its agent delegated to
func (a *API) deleteSession(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	store, session, err := a.pathSession(r, cfg)
	if err != nil {
		return err
	}
	gone, err := store.Delete(r.Context(), session.GetId())
	if err != nil {
		return err
	}
	Write(w, http.StatusOK, map[string]any{"object": "icebath.session.deleted", "id": session.GetId(), "deleted": true, "sessions": gone})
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
	if message.GetToolCallId() != "" {
		out["tool_call_id"], out["tool_name"] = message.GetToolCallId(), message.GetToolName()
	}
	if calls := message.GetToolCalls(); len(calls) > 0 {
		told := make([]any, 0, len(calls))
		for _, call := range calls {
			told = append(told, map[string]any{"id": call.GetId(), "type": "function",
				"function": map[string]any{"name": call.GetName(), "arguments": call.GetArguments()}})
		}
		out["tool_calls"] = told
	}
	if message.GetCompacted() {
		out["compacted"] = true
	}
	return out
}

// Tells what was said in a session, a page at a time
func (a *API) sessionMessages(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	store, session, err := a.pathSession(r, cfg)
	if err != nil {
		return err
	}
	view := sessions.Model
	if Flag(r.URL.Query().Get("include_compacted"), false) {
		view = sessions.Display
	}
	messages, err := store.Messages(r.Context(), session.GetId(), view)
	if err != nil {
		return err
	}
	messages = slices.DeleteFunc(messages, func(message *sessionsv1.Message) bool {
		return message.GetRemoved() || message.GetModelOnly() || message.GetDisplay() == "hidden" || message.GetRole() == sessionsv1.Role_ROLE_SYSTEM
	})
	order := "asc"
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("order")), "desc") {
		order = "desc"
		slices.Reverse(messages)
	}
	total := len(messages)
	limit, offset := counted(r, "limit", 100, 1000), counted(r, "offset", 0, 1_000_000)
	page := messages[min(offset, total):min(offset+limit, total)]
	data := make([]any, 0, len(page))
	for _, message := range page {
		data = append(data, messageTold(session.GetId(), message))
	}
	Write(w, http.StatusOK, map[string]any{"object": "list", "session_id": session.GetId(), "data": data,
		"pagination": map[string]any{"limit": limit, "offset": offset, "order": order, "total": total, "has_more": offset+limit < total}})
	return nil
}

// Branches a session: the branch holds what was said so far and goes its own way from there
func (a *API) forkSession(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	store, session, err := a.pathSession(r, cfg)
	if err != nil {
		return err
	}
	var body struct {
		Title  string `json:"title"`
		Before int64  `json:"before_message_id"`
	}
	if r.ContentLength != 0 {
		if err := Decode(w, r, &body); err != nil {
			return err
		}
	}
	branch, err := store.Branch(r.Context(), &sessionsv1.BranchRequest{Id: session.GetId(), Title: strings.TrimSpace(body.Title),
		Before: body.Before, Profile: cfg.Profile(), Source: Source})
	if err != nil {
		return err
	}
	a.sessionAnswer(w, http.StatusCreated, branch)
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
				turned = append(turned, messageTold(session.GetId(), step.Message))
				switch step.Message.GetRole() {
				case sessionsv1.Role_ROLE_ASSISTANT:
					if text := strings.TrimSpace(step.Message.GetText()); text != "" && len(step.Message.GetToolCalls()) > 0 {
						out.send("assistant.commentary", map[string]any{"message_id": message, "text": text, "already_streamed": true})
					}
					for _, call := range step.Message.GetToolCalls() {
						// A call through tool search is told as a call of the tool it runs
						call = tools.Shown(call)
						title, label, sign := a.shown(call.GetName(), call.GetArguments())
						out.send("tool.started", map[string]any{"message_id": message, "tool_name": call.GetName(), "tool_call_id": call.GetId(),
							"title": title, "preview": label, "emoji": sign, "args": call.GetArguments()})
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

// The model a program asks a session to be held to, and where the choice comes from: a name of the profile's own stands for the model
// set for it, the name the agent goes by for the model of the profile, which is no hold at all, and any other name for the model
// itself where the profile lets programs name models. A name the profile lets no program pick is refused, so no session is told to be
// held to a model while the model of the profile answers in it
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
