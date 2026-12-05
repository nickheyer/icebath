package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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

// What a program asks of the agent the way the responses API of OpenAI has it, and the answers kept of it
func (a *API) responses() []Route {
	return []Route{
		{Name: "responses", Method: http.MethodPost, Path: "/v1/responses", Handle: a.respond},
		{Name: "response", Method: http.MethodGet, Path: "/v1/responses/{response_id}", Handle: a.response},
		{Name: "response_delete", Method: http.MethodDelete, Path: "/v1/responses/{response_id}", Handle: a.forget},
	}
}

// A request of the responses API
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
}

// The messages a request gives as what was said before: each names who wrote it and what it said. Given ones stand in place of
// everything else that tells what was said before, so of the input only the last message counts, the one to answer
func withHistory(raw json.RawMessage, messages []chatMessage) ([]chatMessage, bool, error) {
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("[]")) {
		return messages, false, nil
	}
	var entries []map[string]json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		return nil, false, invalid("conversation_history must be a list of message objects.")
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
			return nil, false, invalid("Message %d of the conversation_history has no role or no content. Give each message both.", i)
		}
		out = append(out, chatMessage{Role: role, Content: entry["content"]})
	}
	if len(input) > 0 {
		out = append(out, input[len(input)-1])
	}
	return out, true, nil
}

// The messages the input of a request tells: text is one message of the user, and of a list each item that is a message counts, what
// it tells of tools and reasoning being the agent's own to keep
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
		return nil, invalid("input must be text or a list of items.")
	}
	for _, item := range items {
		if kind := strings.ToLower(strings.TrimSpace(item.Type)); (kind == "" || kind == "message") && item.Role != "" {
			out = append(out, chatMessage{Role: item.Role, Content: item.Content})
		}
	}
	return out, nil
}

// The name of the conversation a request goes on in, which clients write as a word or as a thing with an id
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

// clipped returns a tool result within the "Tool result length" limit, the context budget for tool results that a client sends back to
// its model as history. A longer result ends with a line saying how many characters were left out. A limit of 0 keeps it whole.
func clipped(text string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(text) <= limit {
		return text
	}
	runes := []rune(text)
	return string(runes[:limit]) + fmt.Sprintf("\n[%d more characters were left out]", len(runes)-limit)
}

// An answer of the responses API as it is put together while the agent works: the things it did, in order, and what it wrote
type responding struct {
	id, model string
	created   int64
	limit     int
	// What goes out as events while the answer is made, nil for an answer sent whole
	out      *stream
	sequence int
	items    []map[string]any
	// Places of the calls that have not ended, by their ids, and of the message and the reasoning being written; -1 for none
	calls              map[string]int
	message, reasoning int
	text, thought      strings.Builder
}

func (r *responding) envelope(status string) map[string]any {
	return map[string]any{"id": r.id, "object": "response", "status": status, "created_at": r.created, "model": r.model}
}

// Sends one event of the stream, numbered in order
func (r *responding) emit(kind string, data map[string]any) {
	if r.out == nil {
		return
	}
	data["type"], data["sequence_number"] = kind, r.sequence
	r.sequence++
	r.out.send(kind, data)
}

// Adds a thing the answer holds and gives its place
func (r *responding) add(item map[string]any) int {
	r.items = append(r.items, item)
	index := len(r.items) - 1
	r.emit("response.output_item.added", map[string]any{"output_index": index, "item": item})
	return index
}

// Says the thing at the place is whole
func (r *responding) done(index int) {
	r.items[index]["status"] = "completed"
	r.emit("response.output_item.done", map[string]any{"output_index": index, "item": r.items[index]})
}

// Ends the reasoning being written, when some is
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

// Takes one thing the session did into the answer
func (r *responding) take(step runner.Step) {
	switch {
	case step.Restart:
		// What was written so far was dropped: the message starts over where it stands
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
				"status": "in_progress", "name": call.GetName(), "call_id": call.GetId(), "arguments": call.GetArguments()})
		}
		// What the agent wrote on the way to its tools is no part of the answer it ends with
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

// Ends the message being written with what it holds, or with the text given when that is the whole of it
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

// Ends the answer: the message it closes with holds what the reply ended with, and the calls nothing came back for are left as they are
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
	// What streamed is what the answer says, unless the reply ended with other words than were written piece by piece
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

// Keeps an answer so a later request can go on from it, the oldest kept going once more are kept than the profile keeps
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

// respond answers a responses API request: the agent answers the end of the input, continuing from a saved answer, in a conversation the
// program specifies, or in the conversation the input gives.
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
		return invalid("The request has no input. Send what the agent answers as input.")
	}
	tuning, err := tuned(raw)
	if err != nil {
		return err
	}
	name := conversationName(body.Conversation)
	previous := strings.TrimSpace(body.Previous)
	if name != "" && previous != "" {
		return invalid("The request has both a conversation and a previous_response_id. Send only one.")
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
	key, err := named(r, keyHeader)
	if err != nil {
		return err
	}
	var session, conversation string
	switch {
	case explicit:
		// What was said before is what the request says it was, whatever an answer or a conversation it names holds: the answer is
		// written in a session that starts with it, which a conversation the request names goes on in from here
		store, err := a.runner.Store(cfg)
		if err != nil {
			return err
		}
		if session, err = a.open(ctx, cfg, store, key, sessions.DeriveTitle(asked.first, ""), asked.history); err != nil {
			return err
		}
		if name != "" {
			conversation = "conversation:" + name
		}
	case previous != "":
		before, ok := a.kept(cfg).Responses[previous]
		if !ok || before.Session == "" {
			return missing("response_not_found", "The previous response %s was not found.", previous)
		}
		store, err := a.runner.Store(cfg)
		if err != nil {
			return err
		}
		found, err := a.resolve(ctx, cfg, store, before.Session)
		if err != nil {
			return err
		}
		session = found.GetId()
	case name != "":
		conversation = "conversation:" + name
		if session, err = a.conversing(ctx, cfg, conversation, key, asked.first, nil, false); err != nil {
			return err
		}
	default:
		conversation = derived("responses\x00"+key+"\x00"+asked.system, asked.first)
		if session, err = a.conversing(ctx, cfg, conversation, key, asked.first, asked.history, true); err != nil {
			return err
		}
	}
	answering := &responding{id: "resp_" + strs.Random(14), model: strs.Filled(strings.TrimSpace(body.Model), modelName(cfg)),
		created: time.Now().Unix(), limit: cfg.GetInt(apiconfig.ToolOutputLimit), calls: map[string]int{}, message: -1, reasoning: -1}
	ask := asking{session: session, title: sessions.DeriveTitle(asked.first, ""), text: strs.Filled(strings.TrimSpace(asked.last.text), lookAt),
		media: asked.last.media, system: asked.system, route: a.route(cfg, body.Model, body.Provider), tuning: tuning}
	headers := map[string]string{sessionHeader: session}
	if key != "" {
		headers[keyHeader] = key
	}
	keeps := Flag(body.Store, true)
	// Takes what the agent does into the answer as it answers, and keeps the answer where the request has it kept
	work := func(ctx context.Context, t *turn) (map[string]any, error) {
		if answering.out != nil {
			started := answering.envelope("in_progress")
			started["output"] = []any{}
			answering.emit("response.created", map[string]any{"response": started})
		}
		for {
			taken, over, err := t.steps.next(ctx, keepalive)
			if err != nil {
				t.stop()
				return nil, err
			}
			if over {
				break
			}
			if len(taken) == 0 && answering.out != nil && !answering.out.beat() {
				t.stop()
				return nil, context.Canceled
			}
			for _, step := range taken {
				answering.take(step)
			}
		}
		reply := t.run.Reply
		a.moved(cfg, conversation, reply.Session)
		answer, status := answering.finish(reply, a.inlined(cfg, reply.Text), t.used(context.WithoutCancel(ctx)))
		if keeps {
			a.store(cfg, answering.id, answer, strs.Filled(reply.Session, session))
		}
		answering.emit("response."+status, map[string]any{"response": answer})
		return answer, nil
	}
	if Flag(body.Stream, false) {
		// A stream carries its prompts to the program, so somebody may answer them. A request the agent can't take, such as one past the
		// most the profile answers at once, is refused before the stream begins, with the status that says why
		t, err := a.begin(ctx, cfg, ask)
		if err != nil {
			return err
		}
		answering.out = events(w, headers)
		work(ctx, t)
		return nil
	}
	ask.unattended = true
	return a.once(w, r, cfg, "responses", raw, func() (int, map[string]string, any, error) {
		t, err := a.begin(ctx, cfg, ask)
		if err != nil {
			return 0, nil, nil, err
		}
		answer, err := work(ctx, t)
		return http.StatusOK, headers, answer, err
	})
}

// Tells an answer kept before
func (a *API) response(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	id := r.PathValue("response_id")
	kept, ok := a.stored(cfg, id)
	if !ok {
		return missing("response_not_found", "There is no response %s.", id)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write(kept.Body)
	return nil
}

// Lets go of an answer kept before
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
		return missing("response_not_found", "There is no response %s.", id)
	}
	Write(w, http.StatusOK, map[string]any{"id": id, "object": "response", "deleted": true})
	return nil
}
