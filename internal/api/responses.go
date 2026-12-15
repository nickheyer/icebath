package api

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	apiconfig "github.com/nickheyer/icebath/v2/internal/api/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// responses returns the OpenAI Responses API routes.
func (a *API) responses() []Route {
	return []Route{
		{Name: "responses", Method: http.MethodPost, Path: "/v1/responses", Handle: a.respond},
		{Name: "response", Method: http.MethodGet, Path: "/v1/responses/{response_id}", Handle: a.response},
		{Name: "response_delete", Method: http.MethodDelete, Path: "/v1/responses/{response_id}", Handle: a.forget},
	}
}

// responsesRequest is the JSON request body for /v1/responses.
type responsesRequest struct {
	Model        string          `json:"model"`
	Provider     string          `json:"provider"`
	Input        json.RawMessage `json:"input"`
	Instructions string          `json:"instructions"`
	Previous     string          `json:"previous_response_id"`
	Conversation json.RawMessage `json:"conversation"`
	History      json.RawMessage `json:"conversation_history"`
	Store        any             `json:"store"`
	Stream       any             `json:"stream"`
	Truncation   string          `json:"truncation"`
}

// truncatedHistory is how many history messages a request with truncation "auto" keeps.
const truncatedHistory = 100

// truncated keeps the newest truncatedHistory messages of history, always keeping compaction summaries wherever they sit.
func truncated(history []said) []said {
	if len(history) <= truncatedHistory {
		return history
	}
	keep := make([]bool, len(history))
	left := truncatedHistory
	for i, one := range history {
		if left > 0 && sessions.IsSummary(one.text) {
			keep[i] = true
			left--
		}
	}
	for i := len(history) - 1; i >= 0 && left > 0; i-- {
		if !keep[i] {
			keep[i] = true
			left--
		}
	}
	out := make([]said, 0, truncatedHistory)
	for i, one := range history {
		if keep[i] {
			out = append(out, one)
		}
	}
	return out
}

// withHistory replaces prior input conversation turns with explicit conversation_history entries, preserving system messages and the final user input.
func withHistory(raw json.RawMessage, messages []chatMessage) ([]chatMessage, bool, error) {
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("[]")) {
		return messages, false, nil
	}
	var entries []map[string]json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		return nil, false, invalid("conversation_history must be an array of message objects.")
	}
	var out, input []chatMessage
	for _, message := range messages {
		if role := strings.ToLower(strings.TrimSpace(message.Role)); role == "system" || role == "developer" {
			out = append(out, message)
		} else {
			input = append(input, message)
		}
	}
	for i, entry := range entries {
		var role string
		if json.Unmarshal(entry["role"], &role) != nil || strings.TrimSpace(role) == "" || len(entry["content"]) == 0 {
			return nil, false, invalid("Message %d in conversation_history must include both role and content.", i)
		}
		out = append(out, chatMessage{Role: role, Content: entry["content"]})
	}
	if len(input) > 0 {
		out = append(out, input[len(input)-1])
	}
	return out, true, nil
}

// inputMessages parses instructions and input string or item list into chat messages.
func inputMessages(raw json.RawMessage, instructions string) ([]chatMessage, error) {
	var out []chatMessage
	if text := strings.TrimSpace(instructions); text != "" {
		told, _ := json.Marshal(text)
		out = append(out, chatMessage{Role: "system", Content: told})
	}
	var plain string
	if json.Unmarshal(raw, &plain) == nil {
		return append(out, chatMessage{Role: "user", Content: raw}), nil
	}
	var items []struct {
		Type    string          `json:"type"`
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, invalid("input must be a string or an array of items.")
	}
	for _, item := range items {
		if kind := strings.ToLower(strings.TrimSpace(item.Type)); (kind == "" || kind == "message") && item.Role != "" {
			out = append(out, chatMessage{Role: item.Role, Content: item.Content})
		}
	}
	return out, nil
}

// conversationName extracts the conversation ID from either a string or an object with an id field.
func conversationName(raw json.RawMessage) string {
	var name string
	if json.Unmarshal(raw, &name) == nil {
		return strings.TrimSpace(name)
	}
	var held struct {
		ID string `json:"id"`
	}
	json.Unmarshal(raw, &held)
	return strings.TrimSpace(held.ID)
}

// clipped truncates tool output to limit runes when limit is positive, appending an omission count.
func clipped(text string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(text) <= limit {
		return text
	}
	runes := []rune(text)
	return string(runes[:limit]) + fmt.Sprintf("\n[%d characters omitted]", len(runes)-limit)
}

// responding accumulates output items and optionally emits streaming Responses API SSE events.
type responding struct {
	id, model string
	created   int64
	limit     int
	// SSE stream writer, or nil for synchronous responses.
	out      *stream
	sequence int
	items    []map[string]any
	// Output indices for in-flight tool calls, active message, and active reasoning item (-1 when inactive).
	calls              map[string]int
	message, reasoning int
	text, thought      strings.Builder
}

func (r *responding) envelope(status string) map[string]any {
	return map[string]any{"id": r.id, "object": "response", "status": status, "created_at": r.created, "model": r.model}
}

// emit sends a sequentially numbered SSE event when streaming.
func (r *responding) emit(kind string, data map[string]any) {
	if r.out == nil {
		return
	}
	data["type"], data["sequence_number"] = kind, r.sequence
	r.sequence++
	r.out.send(kind, data)
}

// add appends an output item and emits response.output_item.added.
func (r *responding) add(item map[string]any) int {
	r.items = append(r.items, item)
	index := len(r.items) - 1
	r.emit("response.output_item.added", map[string]any{"output_index": index, "item": item})
	return index
}

// done marks an output item completed and emits response.output_item.done.
func (r *responding) done(index int) {
	r.items[index]["status"] = "completed"
	r.emit("response.output_item.done", map[string]any{"output_index": index, "item": r.items[index]})
}

// settle closes any active reasoning summary item.
func (r *responding) settle() {
	if r.reasoning < 0 {
		return
	}
	index, text := r.reasoning, r.thought.String()
	r.reasoning = -1
	r.thought.Reset()
	part := map[string]any{"type": "summary_text", "text": text}
	r.items[index]["summary"] = []any{part}
	id := r.items[index]["id"]
	r.emit("response.reasoning_summary_text.done", map[string]any{"item_id": id, "output_index": index, "summary_index": 0, "text": text})
	r.emit("response.reasoning_summary_part.done", map[string]any{"item_id": id, "output_index": index, "summary_index": 0, "part": part})
	r.done(index)
}

// take applies a single runner step to the accumulated response items and SSE stream.
func (r *responding) take(step runner.Step) {
	switch {
	case step.Restart:
		// Discard buffered message text on turn restart.
		r.text.Reset()
	case step.Reasoning != "":
		if r.reasoning < 0 {
			r.reasoning = r.add(map[string]any{"id": fmt.Sprintf("rs_%s_%d", r.id[5:], len(r.items)), "type": "reasoning", "status": "in_progress",
				"summary": []any{}})
			r.emit("response.reasoning_summary_part.added", map[string]any{"item_id": r.items[r.reasoning]["id"], "output_index": r.reasoning,
				"summary_index": 0, "part": map[string]any{"type": "summary_text", "text": ""}})
		}
		r.thought.WriteString(step.Reasoning)
		r.emit("response.reasoning_summary_text.delta", map[string]any{"item_id": r.items[r.reasoning]["id"], "output_index": r.reasoning,
			"summary_index": 0, "delta": step.Reasoning})
	case step.Delta != "":
		r.settle()
		if r.message < 0 {
			r.message = r.add(map[string]any{"id": "msg_" + r.id[5:], "type": "message", "status": "in_progress", "role": "assistant",
				"content": []any{}})
		}
		r.text.WriteString(step.Delta)
		r.emit("response.output_text.delta", map[string]any{"item_id": r.items[r.message]["id"], "output_index": r.message, "content_index": 0,
			"delta": step.Delta, "logprobs": []any{}})
	case step.Message != nil && step.Message.GetRole() == sessionsv1.Role_ROLE_ASSISTANT:
		r.settle()
		for _, call := range step.Message.GetToolCalls() {
			r.calls[call.GetId()] = r.add(map[string]any{"id": fmt.Sprintf("fc_%s_%d", r.id[5:], len(r.items)), "type": "function_call",
				"status": "in_progress", "name": call.GetName(), "call_id": call.GetId(),
				"arguments": cmp.Or(call.GetShown(), call.GetArguments())})
		}
		// Close intermediate assistant message text before emitting tool calls.
		if len(step.Message.GetToolCalls()) > 0 && r.message >= 0 {
			r.close()
		}
	case step.Message != nil && step.Message.GetRole() == sessionsv1.Role_ROLE_TOOL:
		index, known := r.calls[step.Message.GetToolCallId()]
		if !known {
			return
		}
		delete(r.calls, step.Message.GetToolCallId())
		r.done(index)
		result := r.add(map[string]any{"id": fmt.Sprintf("fco_%s_%d", r.id[5:], len(r.items)), "type": "function_call_output",
			"call_id": step.Message.GetToolCallId(), "status": "in_progress",
			"output": []any{map[string]any{"type": "input_text", "text": clipped(step.Message.GetText(), r.limit)}}})
		r.done(result)
	}
}

// close finalizes the active assistant message item.
func (r *responding) close() {
	if r.message < 0 {
		return
	}
	index, text := r.message, r.text.String()
	r.message = -1
	r.text.Reset()
	r.items[index]["content"] = []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}
	r.emit("response.output_text.done", map[string]any{"item_id": r.items[index]["id"], "output_index": index, "content_index": 0, "text": text,
		"logprobs": []any{}})
	r.done(index)
}

// finish finalizes the response envelope, status, output message, and usage.
func (r *responding) finish(reply runner.Reply, final string, used usage) (map[string]any, string) {
	r.settle()
	status := "completed"
	switch reason, completed := finished(reply); {
	case !completed && strings.TrimSpace(final) == "" && reason == "error":
		status = "failed"
	case !completed:
		status = "incomplete"
	}
	if strings.TrimSpace(final) == "" {
		final = strs.Filled(reply.Failure, noAnswer)
	}
	// Replace streamed text if post-processing altered the final reply, or create a message item if nothing streamed.
	if r.message >= 0 && r.text.String() != final {
		r.text.Reset()
		r.text.WriteString(final)
	} else if r.message < 0 {
		r.message = r.add(map[string]any{"id": "msg_" + r.id[5:] + "_" + fmt.Sprint(len(r.items)), "type": "message", "status": "in_progress",
			"role": "assistant", "content": []any{}})
		r.text.WriteString(final)
		if r.out != nil {
			r.emit("response.output_text.delta", map[string]any{"item_id": r.items[r.message]["id"], "output_index": r.message, "content_index": 0,
				"delta": final, "logprobs": []any{}})
		}
	}
	r.close()
	answer := r.envelope(status)
	output := make([]any, len(r.items))
	for i, item := range r.items {
		output[i] = item
	}
	answer["output"] = output
	answer["usage"] = map[string]any{"input_tokens": used.Input, "output_tokens": used.Output, "total_tokens": used.Input + used.Output}
	if status == "failed" {
		answer["error"] = map[string]any{"code": "agent_error", "message": strs.Filled(reply.Failure, noAnswer)}
	}
	return answer, status
}

// store persists a response for follow-up requests, pruning the oldest beyond StoredResponses.
func (a *API) store(cfg *config.Config, id string, answer map[string]any, session string) {
	body, err := json.Marshal(answer)
	if err != nil {
		return
	}
	a.keep(cfg, func(state *kept) {
		state.Responses[id] = &answered{Body: body, Session: session, At: time.Now()}
		trim(state.Responses, max(cfg.GetInt(apiconfig.StoredResponses), 1), func(kept *answered) time.Time { return kept.At })
	})
}

// respond handles POST /v1/responses, continuing from a previous response or conversation session.
func (a *API) respond(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	var raw json.RawMessage
	if err := Decode(w, r, &raw); err != nil {
		return err
	}
	var body responsesRequest
	if err := json.Unmarshal(raw, &body); err != nil {
		return unshaped()
	}
	if input := bytes.TrimSpace(body.Input); len(input) == 0 || bytes.Equal(input, []byte("null")) {
		return invalid("Request is missing input.")
	}
	tuning, err := tuned(raw)
	if err != nil {
		return err
	}
	name := conversationName(body.Conversation)
	previous := strings.TrimSpace(body.Previous)
	if name != "" && previous != "" {
		return invalid("Cannot specify both conversation and previous_response_id. Provide only one.")
	}
	ctx := r.Context()
	messages, err := inputMessages(body.Input, body.Instructions)
	if err != nil {
		return err
	}
	messages, explicit, err := withHistory(body.History, messages)
	if err != nil {
		return err
	}
	asked, err := a.messages(ctx, cfg, messages)
	if err != nil {
		return err
	}
	if strings.EqualFold(strings.TrimSpace(body.Truncation), "auto") {
		asked.history = truncated(asked.history)
	}
	key, err := named(r, keyHeader)
	if err != nil {
		return err
	}
	streaming := Flag(body.Stream, false)
	if streaming {
		defer a.attend()()
	}
	// Streaming and buffered requests share one Idempotency-Key record: the transport is not part of the request's identity.
	var identity map[string]json.RawMessage
	json.Unmarshal(raw, &identity)
	delete(identity, "stream")
	same, _ := json.Marshal(identity)
	held, done, err := a.reserve(r, cfg, "responses", same, true, "admission_conflict", func(found replay) {
		if streaming {
			replayStream(w, found)
			return
		}
		respondKept(w, found)
	})
	if err != nil || done {
		return err
	}
	defer held.drop()
	// Reject blocked requests before opening or deriving a session so retrying a refusal leaves nothing in the store.
	if err := a.refusing(cfg); err != nil {
		return err
	}
	store, err := a.runner.Store(cfg)
	if err != nil {
		return err
	}
	var session string
	switch {
	case explicit:
		// Seed a new session from explicit conversation_history, updating the named conversation if specified.
		if name != "" {
			session, err = a.retold(ctx, cfg, store, "conversation:"+name, key, sessions.DeriveTitle(asked.first, ""), asked.history)
		} else {
			session, err = a.open(ctx, cfg, store, key, sessions.DeriveTitle(asked.first, ""), asked.history, false)
		}
		if err != nil {
			return err
		}
	case previous != "":
		before, ok := a.kept(cfg).Responses[previous]
		if !ok || before.Session == "" {
			return missing("response_not_found", "Previous response %s was not found.", previous)
		}
		found, err := a.resolve(ctx, cfg, store, before.Session)
		if err != nil {
			return err
		}
		session = found.GetId()
	case name != "":
		if session, err = a.conversing(ctx, cfg, store, "conversation:"+name, key, asked.first, nil, false); err != nil {
			return err
		}
	case held != nil && key == "":
		// A keyed request without a conversation key lands on one session per Idempotency-Key, so a retry after a failed attempt
		// continues where that attempt stopped instead of opening another session.
		if session, err = a.conversing(ctx, cfg, store, "idempotency:"+held.slot, key, asked.first, nil, false); err != nil {
			return err
		}
	default:
		if session, err = a.conversing(ctx, cfg, store, derived("responses\x00"+key+"\x00"+asked.system, asked.first), key, asked.first,
			asked.history, true); err != nil {
			return err
		}
	}
	answering := &responding{id: "resp_" + strs.Random(14), model: strs.Filled(strings.TrimSpace(body.Model), modelName(cfg)),
		created: time.Now().Unix(), limit: cfg.GetInt(apiconfig.ToolOutputLimit), calls: map[string]int{}, message: -1, reasoning: -1}
	ask := asking{session: session, title: sessions.DeriveTitle(asked.first, ""), text: strs.Filled(strings.TrimSpace(asked.last.text), lookAt),
		media: asked.last.media, system: asked.system, route: a.route(cfg, body.Model, body.Provider, cfg.GetBool(apiconfig.DirectModels)),
		tuning: tuning}
	headers := map[string]string{sessionHeader: session}
	if key != "" {
		headers[keyHeader] = key
	}
	keeps := Flag(body.Store, true)
	// Execute the turn, stream or accumulate steps, and store the finished response when requested. A client that leaves a stream stops
	// the turn, and the incomplete response is still stored so a retry or a later read sees what ran.
	work := func(ctx context.Context, t *turn) map[string]any {
		if answering.out != nil {
			started := answering.envelope("in_progress")
			started["output"] = []any{}
			answering.emit("response.created", map[string]any{"response": started})
		}
		for {
			taken, over, err := t.steps.next(ctx, keepalive)
			if err != nil || len(taken) == 0 && answering.out != nil && !answering.out.beat() {
				t.stop()
				<-t.done
				for _, step := range t.steps.drain() {
					answering.take(step)
				}
				break
			}
			if over {
				break
			}
			for _, step := range taken {
				answering.take(step)
			}
		}
		reply := t.reply()
		answer, status := answering.finish(reply, a.inlined(cfg, reply.Text), t.used(context.WithoutCancel(ctx)))
		if keeps {
			a.store(cfg, answering.id, answer, strs.Filled(reply.Session, session))
		}
		answering.emit("response."+status, map[string]any{"response": answer})
		return answer
	}
	if !streaming {
		ask.unattended = true
	}
	t, err := a.begin(ctx, cfg, ask)
	if err != nil {
		return err
	}
	if streaming {
		// The turn starts before the stream opens, so a refused request still answers with its HTTP status.
		answering.out = events(w, headers)
		answer := work(ctx, t)
		if body, err := json.Marshal(answer); err == nil {
			held.settle(http.StatusOK, headers, body)
		}
		return nil
	}
	answer := work(ctx, t)
	if t.run.Reply.Unstarted {
		return draining()
	}
	body2, err := json.Marshal(answer)
	if err != nil {
		return err
	}
	held.settle(http.StatusOK, headers, body2)
	respondKept(w, replay{Status: http.StatusOK, Headers: headers, Body: body2})
	return nil
}

// replayStream answers a streaming retry of a keyed request with the stored response as one sequence of Responses events.
func replayStream(w http.ResponseWriter, found replay) {
	var answer map[string]any
	if json.Unmarshal(found.Body, &answer) != nil {
		respondKept(w, found)
		return
	}
	replaying := &responding{out: events(w, found.Headers)}
	started := maps.Clone(answer)
	started["status"], started["output"] = "in_progress", []any{}
	replaying.emit("response.created", map[string]any{"response": started})
	items, _ := answer["output"].([]any)
	for index, item := range items {
		replaying.emit("response.output_item.added", map[string]any{"output_index": index, "item": item})
		replaying.emit("response.output_item.done", map[string]any{"output_index": index, "item": item})
	}
	status, _ := answer["status"].(string)
	replaying.emit("response."+strs.Filled(status, "completed"), map[string]any{"response": answer})
}

// response returns a previously stored response by ID.
func (a *API) response(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	id := r.PathValue("response_id")
	kept, ok := a.stored(cfg, id)
	if !ok {
		return missing("response_not_found", "Response %s was not found.", id)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write(kept.Body)
	return nil
}

// forget deletes a stored response by ID.
func (a *API) forget(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	id := r.PathValue("response_id")
	found := false
	if err := a.keep(cfg, func(state *kept) {
		_, found = state.Responses[id]
		delete(state.Responses, id)
	}); err != nil {
		return err
	}
	if !found {
		return missing("response_not_found", "Response %s was not found.", id)
	}
	Write(w, http.StatusOK, map[string]any{"id": id, "object": "response", "deleted": true})
	return nil
}
