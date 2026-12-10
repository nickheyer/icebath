package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	apiconfig "github.com/nickheyer/icebath/v2/internal/api/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// chats returns the OpenAI-compatible chat completions route.
func (a *API) chats() []Route {
	return []Route{
		{Name: "chat_completions", Method: http.MethodPost, Path: "/v1/chat/completions", Handle: a.chatCompletions},
	}
}

// chatRequest is the JSON request body for /v1/chat/completions.
type chatRequest struct {
	Model    string        `json:"model"`
	Provider string        `json:"provider"`
	Messages []chatMessage `json:"messages"`
	Stream   any           `json:"stream"`
}

// chatMessage is a single role/content entry in a chat request.
type chatMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// told holds parsed system instructions, prior conversation turns, and the final user message.
type told struct {
	system  string
	history []said
	last    content
	// First user message text, used with system text to derive a conversation key.
	first string
}

// messages extracts system instructions, prior turns, and the final user message to answer.
func (a *API) messages(ctx context.Context, cfg *config.Config, messages []chatMessage) (told, error) {
	var out told
	var system []string
	last := -1
	for i, message := range messages {
		if role := strings.ToLower(strings.TrimSpace(message.Role)); role == "user" {
			last = i
		}
	}
	for i, message := range messages {
		role := strings.ToLower(strings.TrimSpace(message.Role))
		read, err := a.content(ctx, cfg, message.Content, i != last)
		if err != nil {
			return told{}, err
		}
		text := strings.TrimSpace(read.text)
		switch role {
		case "system", "developer":
			if text != "" {
				system = append(system, text)
			}
		case "user":
			if out.first == "" {
				out.first = text
			}
			if i == last {
				out.last = read
			} else if text != "" {
				out.history = append(out.history, said{sessionsv1.Role_ROLE_USER, text})
			}
		case "assistant":
			// Ignore assistant messages appearing after the final user prompt.
			if text != "" && i < last {
				if n := len(out.history); n > 0 && out.history[n-1].role == sessionsv1.Role_ROLE_ASSISTANT {
					out.history[n-1].text = text
				} else {
					out.history = append(out.history, said{sessionsv1.Role_ROLE_ASSISTANT, text})
				}
			}
		}
	}
	out.system = strings.Join(system, "\n\n")
	if last < 0 || !out.last.visible() {
		return told{}, invalid("Messages must include a user message with content, ending with the prompt to answer.")
	}
	return out, nil
}

// route resolves a requested model and provider against configured aliases and direct provider models.
func (a *API) route(cfg *config.Config, model, from string) modelRoute {
	model, from = strings.TrimSpace(model), strings.TrimSpace(from)
	if _, routes := modelRoutes(cfg); model != "" {
		if named, ok := routes[model]; ok {
			return named
		}
	}
	if model == "" || agentNamed(cfg, model) || !cfg.GetBool(apiconfig.DirectModels) {
		return modelRoute{}
	}
	// Treat "provider/model" as a direct provider route when the prefix matches a configured instance.
	if before, after, cut := strings.Cut(model, "/"); cut && from == "" && after != "" && a.providers != nil &&
		slices.ContainsFunc(a.providers.Instances(cfg), func(instance provider.Instance) bool { return instance.ID == before }) {
		return modelRoute{Provider: before, Model: after}
	}
	return modelRoute{Provider: from, Model: model}
}

// Fallback error message when a turn ends without output or an explicit error.
const noAnswer = "The agent finished without a response. Try again."

// Default prompt text when a user message contains only attachments.
const lookAt = "Inspect the attached content."

// Maximum image file size in bytes inlined into responses.
const inlineLimit = 20 << 20

// hosted maps a sandbox path to its host filesystem path.
func (a *API) hosted(cfg *config.Config, path string) string {
	if a.terminal != nil {
		if host := a.terminal.Hosted(cfg, path); host != "" {
			path = host
		}
	}
	return fsx.ExpandHome(path)
}

// inlined replaces readable MEDIA: image tags with base64 Markdown images.
func (a *API) inlined(cfg *config.Config, text string) string {
	if !strings.Contains(text, "MEDIA:") {
		return text
	}
	return gateway.MediaTags(text, func(tag, named, cut string) string {
		path, rest := a.hosted(cfg, named), ""
		// Preserve trailing sentence punctuation if the trimmed path exists on disk.
		if short := a.hosted(cfg, cut); cut != named && !fsx.IsFile(path) && fsx.IsFile(short) {
			path, rest = short, named[len(cut):]
		}
		if !filepath.IsAbs(path) || !fsx.IsFile(path) || a.runner.Unreadable(cfg, path) != "" {
			return tag
		}
		kind := mime.TypeByExtension(strings.ToLower(filepath.Ext(path)))
		info, err := os.Stat(path)
		if err != nil || info.Size() > inlineLimit || !strings.HasPrefix(kind, "image/") {
			return tag
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return tag
		}
		kind, _, _ = mime.ParseMediaType(kind)
		return "![" + filepath.Base(path) + "](data:" + kind + ";base64," + base64.StdEncoding.EncodeToString(data) + ")" + rest
	})
}

// chatUsage formats token counts for OpenAI chat completion responses.
func chatUsage(used usage) map[string]any {
	return map[string]any{"prompt_tokens": used.Input, "completion_tokens": used.Output, "total_tokens": used.Input + used.Output}
}

// extras builds the icebath extension object attached to incomplete or failed chat completions.
func extras(reply runner.Reply, reason string, completed bool) map[string]any {
	return map[string]any{"completed": completed, "partial": !completed && strings.TrimSpace(reply.Text) != "", "failed": reply.Failure != "",
		"stopped": reply.Stopped, "waiting": reply.Waiting, "error": reply.Failure, "finish_reason": reason}
}

// chatCompletions handles /v1/chat/completions requests, returning a single reply or an SSE stream.
func (a *API) chatCompletions(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	var raw json.RawMessage
	if err := Decode(w, r, &raw); err != nil {
		return err
	}
	var body chatRequest
	if err := json.Unmarshal(raw, &body); err != nil || len(body.Messages) == 0 {
		return invalid("Request is missing messages. Send them as a list under messages.")
	}
	tuning, err := tuned(raw)
	if err != nil {
		return err
	}
	ctx := r.Context()
	asked, err := a.messages(ctx, cfg, body.Messages)
	if err != nil {
		return err
	}
	key, err := named(r, keyHeader)
	if err != nil {
		return err
	}
	given, err := named(r, sessionHeader)
	if err != nil {
		return err
	}
	// Resume a named session if provided; otherwise derive or match the conversation session.
	store, err := a.runner.Store(cfg)
	if err != nil {
		return err
	}
	var session string
	switch {
	case given != "":
		if found, err := store.Resolve(ctx, cfg.Profile(), given); err == nil && found.GetProfile() == cfg.Profile() {
			session = found.GetId()
		} else if session, err = a.conversing(ctx, cfg, store, "id:"+given, key, asked.first, nil, false); err != nil {
			return err
		}
	default:
		if session, err = a.conversing(ctx, cfg, store, derived(key+"\x00"+asked.system, asked.first), key, asked.first, asked.history,
			true); err != nil {
			return err
		}
	}
	model := strs.Filled(strings.TrimSpace(body.Model), modelName(cfg))
	id, created := "chatcmpl-"+strs.Random(15)[:29], time.Now().Unix()
	ask := asking{session: session, title: sessions.DeriveTitle(asked.first, ""), text: strings.TrimSpace(asked.last.text), media: asked.last.media,
		system: asked.system, route: a.route(cfg, body.Model, body.Provider), tuning: tuning}
	if ask.text == "" {
		ask.text = lookAt
	}
	headers := map[string]string{sessionHeader: strs.Filled(given, session)}
	if key != "" {
		headers[keyHeader] = key
	}
	if Flag(body.Stream, false) {
		return a.chatStream(w, r, cfg, ask, id, model, created, headers)
	}
	ask.unattended, ask.whole = true, true
	return a.once(w, r, cfg, "chat_completions", raw, func() (int, map[string]string, any, error) {
		t, err := a.begin(ctx, cfg, ask)
		if err != nil {
			return 0, nil, nil, err
		}
		reply := t.wait(ctx)
		reason, completed := finished(reply)
		text := a.inlined(cfg, reply.Text)
		if given == "" {
			headers[sessionHeader] = strs.Filled(reply.Session, session)
		}
		if !completed {
			headers["X-Icebath-Completed"], headers["X-Icebath-Partial"] = "false", map[bool]string{true: "true", false: "false"}[text != ""]
			if reply.Failure != "" {
				// HTTP servers and proxies refuse oversized header blocks (commonly 8 KB), so this header is cut to 200 characters, and the
				// body's icebath.error field has the full error.
				headers["X-Icebath-Error"] = strs.Clip(strs.Line(reply.Failure), 200)
			}
		}
		if text == "" && !completed {
			return http.StatusBadGateway, headers, map[string]any{"error": map[string]any{"message": strs.Filled(reply.Failure, noAnswer),
				"type": serverError, "param": nil, "code": "agent_incomplete", "icebath": extras(reply, reason, completed)}}, nil
		}
		message := map[string]any{"role": "assistant", "content": text}
		if thought := t.thought(); thought != "" {
			message["reasoning_content"] = thought
		}
		answer := map[string]any{"id": id, "object": "chat.completion", "created": created, "model": model,
			"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": reason}},
			"usage":   chatUsage(t.used(context.WithoutCancel(ctx)))}
		if !completed {
			answer["icebath"] = extras(reply, reason, completed)
		}
		return http.StatusOK, headers, answer, nil
	})
}

// once deduplicates non-streaming responses by Idempotency-Key and request fingerprint.
func (a *API) once(w http.ResponseWriter, r *http.Request, cfg *config.Config, what string, raw []byte,
	work func() (int, map[string]string, any, error)) error {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	respond := func(status int, headers map[string]string, body []byte) {
		for name, value := range headers {
			w.Header().Set(name, value)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write(body)
	}
	run := func() (int, map[string]string, []byte, error) {
		status, headers, answer, err := work()
		if err != nil {
			return 0, nil, nil, err
		}
		body, err := json.Marshal(answer)
		return status, headers, body, err
	}
	if key == "" {
		status, headers, body, err := run()
		if err != nil {
			return err
		}
		respond(status, headers, body)
		return nil
	}
	var compact bytes.Buffer
	if json.Compact(&compact, raw) != nil {
		compact.Write(raw)
	}
	sum := sha256.Sum256(compact.Bytes())
	fingerprint, scoped := hex.EncodeToString(sum[:]), what+"\x00"+key
	var before replay
	release, done, err := a.take(r.Context(), cfg.Profile()+"\x00"+scoped+"\x00"+fingerprint, func() bool {
		var ok bool
		before, ok = a.replayed(cfg, scoped)
		return ok && before.Fingerprint == fingerprint
	})
	if err != nil {
		return err
	}
	if done {
		if before.Headers == nil {
			before.Headers = map[string]string{}
		}
		before.Headers[replayedHeader] = "true"
		respond(before.Status, before.Headers, before.Body)
		return nil
	}
	defer release()
	status, headers, body, err := run()
	if err != nil {
		return err
	}
	if headers == nil {
		headers = map[string]string{}
	}
	// Cache only 2xx responses so failed requests can be retried.
	if status/100 == 2 {
		a.keep(cfg, func(state *kept) {
			state.Replays[scoped] = replay{Fingerprint: fingerprint, Status: status, Headers: headers, Body: body, At: time.Now()}
		})
	}
	respond(status, headers, body)
	return nil
}

// take acquires an in-flight lock for flight or returns early if kept reports a cached result.
func (a *API) take(ctx context.Context, flight string, kept func() bool) (release func(), done bool, err error) {
	for {
		if kept() {
			return nil, true, nil
		}
		a.mu.Lock()
		going, busy := a.flights[flight]
		if !busy {
			going = make(chan struct{})
			a.flights[flight] = going
		}
		a.mu.Unlock()
		if !busy {
			return func() {
				a.mu.Lock()
				delete(a.flights, flight)
				a.mu.Unlock()
				close(going)
			}, false, nil
		}
		select {
		case <-going:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
}
