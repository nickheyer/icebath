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

	"github.com/rs/zerolog/log"

	apiconfig "github.com/lotekrelay/icebath/v2/internal/api/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// chats returns the OpenAI-compatible chat completions route.
func (a *API) chats() []Route {
	return []Route{
		{Name: "chat_completions", Method: http.MethodPost, Path: "/v1/chat/completions", Handle: a.chatCompletions},
	}
}

// chatRequest is the JSON request body for /v1/chat/completions.
type chatRequest struct {
	Model    string          `json:"model"`
	Provider string          `json:"provider"`
	Messages []chatMessage   `json:"messages"`
	Stream   any             `json:"stream"`
	Author   json.RawMessage `json:"author"`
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
// An explicit provider is always honored, and a bare model without provider is honored only when allowBare is true.
func (a *API) route(cfg *config.Config, model, from string, allowBare bool) modelRoute {
	model, from = strings.TrimSpace(model), strings.TrimSpace(from)
	// A mixture preset is named by provider MixtureProvider, or as MixtureProvider/<preset>.
	if preset, named := strings.CutPrefix(model, MixtureProvider+"/"); named || strings.EqualFold(from, MixtureProvider) {
		if !named {
			preset = model
		}
		if presets, _ := a.mixture(cfg); slices.Contains(presets, preset) {
			return modelRoute{Provider: MixtureProvider, Model: preset}
		}
		return modelRoute{}
	}
	if _, routes := modelRoutes(cfg); model != "" {
		if named, ok := routes[model]; ok {
			if from != "" {
				named.Provider = from
			}
			return named
		}
	}
	if agentNamed(cfg, model) {
		model = ""
	}
	if from == "" && (model == "" || !allowBare) {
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
	author, err := authorOf(body.Author)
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
	// Resume a named session if provided, and otherwise derive or match the conversation session.
	place := func() (string, error) {
		store, err := a.runner.Store(cfg)
		if err != nil {
			return "", err
		}
		if given != "" {
			if found, err := store.Resolve(ctx, cfg.Profile(), given); err == nil && found.GetProfile() == cfg.Profile() {
				return found.GetId(), nil
			}
			return a.conversing(ctx, cfg, store, "id:"+given, key, asked.first, nil, false)
		}
		return a.conversing(ctx, cfg, store, derived(key+"\x00"+asked.system, asked.first), key, asked.first, asked.history, true)
	}
	model := strs.Filled(strings.TrimSpace(body.Model), modelName(cfg))
	id, created := "chatcmpl-"+strs.Random(15)[:29], time.Now().Unix()
	ask := asking{title: sessions.DeriveTitle(asked.first, ""), text: strs.Filled(strings.TrimSpace(asked.last.text), lookAt),
		media: asked.last.media, system: asked.system, route: a.route(cfg, body.Model, body.Provider, cfg.GetBool(apiconfig.DirectModels)),
		tuning: tuning, author: author}
	headers := map[string]string{}
	if key != "" {
		headers[keyHeader] = key
	}
	if Flag(body.Stream, false) {
		// Reject blocked requests before deriving or creating a session so retrying a refusal leaves nothing in the store.
		if err := a.refusing(cfg); err != nil {
			return err
		}
		session, err := place()
		if err != nil {
			return err
		}
		ask.session, headers[sessionHeader] = session, strs.Filled(given, session)
		if answered, err := a.botChatStream(w, r, cfg, session, given, ask, id, model, created, headers); answered || err != nil {
			return err
		}
		defer a.attend()()
		return a.chatStream(w, r, cfg, ask, id, model, created, headers)
	}
	ask.unattended, ask.whole = true, true
	return a.once(w, r, cfg, "chat_completions", raw, false, func(*claim) (int, map[string]string, any, error) {
		// The refusal comes after the idempotency reservation, so a kept answer is still replayed, and before any session is made.
		if err := a.refusing(cfg); err != nil {
			return 0, nil, nil, err
		}
		session, err := place()
		if err != nil {
			return 0, nil, nil, err
		}
		ask.session, headers[sessionHeader] = session, strs.Filled(given, session)
		if status, answer, answered, err := a.botChatCompletion(ctx, cfg, session, given, ask, id, model, created, headers); answered || err != nil {
			return status, headers, answer, err
		}
		defer a.attend()()
		t, err := a.begin(ctx, cfg, ask)
		if err != nil {
			return 0, nil, nil, err
		}
		reply := t.wait(ctx)
		if reply.Unstarted {
			return 0, nil, nil, draining()
		}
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

// claim is the Idempotency-Key reservation a keyed request holds while it is answered.
type claim struct {
	api               *API
	cfg               *config.Config
	key, slot, finger string
	// strict marks Responses and run requests: a key reused for another request is refused, and a reservation left without a reply is
	// refused as possibly executed.
	strict  bool
	release func()
	ended   bool
}

// settle stores a 2xx reply for exact retries and releases the reservation. A failed request leaves the key free for a retry.
func (c *claim) settle(status int, headers map[string]string, body []byte) {
	if c == nil || c.ended {
		return
	}
	c.ended = true
	defer c.release()
	if status/100 != 2 {
		c.forget()
		return
	}
	if err := c.api.keep(c.cfg, func(state *kept) {
		state.Replays[c.slot] = replay{Fingerprint: c.finger, Status: status, Headers: headers, Body: body, At: time.Now()}
	}); err != nil {
		log.Warn().Err(err).Str("profile", c.cfg.Profile()).Msg("Failed to store the reply of an idempotent API request")
	}
}

// drop releases a reservation whose request failed before it had a reply, leaving the key free for a retry.
func (c *claim) drop() {
	if c == nil || c.ended {
		return
	}
	c.ended = true
	c.forget()
	c.release()
}

// forget removes this request's reservation record when it holds one.
func (c *claim) forget() {
	if !c.strict {
		return
	}
	if err := c.api.keep(c.cfg, func(state *kept) {
		if found, ok := state.Replays[c.slot]; ok && found.Status == 0 && found.Instance == c.api.instance {
			delete(state.Replays, c.slot)
		}
	}); err != nil {
		log.Warn().Err(err).Str("profile", c.cfg.Profile()).Msg("Failed to release the Idempotency-Key of a failed API request")
	}
}

// reserve answers an exact retry of a keyed request through replayed before the request resolves any session or conversation name, so
// a retry never moves a conversation or opens a session. It returns a nil claim for a request without an Idempotency-Key, and true when
// the request was answered.
func (a *API) reserve(r *http.Request, cfg *config.Config, what string, identity []byte, strict bool, conflicting string,
	replayed func(replay)) (*claim, bool, error) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" {
		return nil, false, nil
	}
	if !validKey(key) {
		return nil, false, &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_idempotency_key",
			Message: "Invalid Idempotency-Key. Send 1 to 255 printable ASCII characters without spaces."}
	}
	var compact bytes.Buffer
	if json.Compact(&compact, identity) != nil {
		compact.Write(identity)
	}
	// The declared session key is part of the request's identity: the same body under another conversation key is another request.
	compact.WriteString("\x00" + strings.TrimSpace(r.Header.Get(keyHeader)))
	sum := sha256.Sum256(compact.Bytes())
	held := &claim{api: a, cfg: cfg, key: key, slot: what + "\x00" + ownerScope(cfg, r.Context()) + "\x00" + key,
		finger: hex.EncodeToString(sum[:]), strict: strict}
	var before replay
	var found bool
	release, done, err := a.take(r.Context(), cfg.Profile()+"\x00"+held.slot, func() bool {
		before, found = a.replayed(cfg, held.slot)
		return found && before.Status != 0 && (before.Fingerprint == held.finger || strict)
	})
	if err != nil {
		return nil, false, err
	}
	conflict := &failure{Status: http.StatusConflict, Kind: invalidRequest, Code: conflicting,
		Message: "The Idempotency-Key was already used for a different request. Use a new key for this request."}
	if done {
		if before.Fingerprint != held.finger {
			return nil, false, conflict
		}
		if before.Headers == nil {
			before.Headers = map[string]string{}
		}
		before.Headers[replayedHeader] = "true"
		replayed(before)
		return nil, true, nil
	}
	held.release = release
	// A reservation without a reply belongs to a request still running in another process, or to one that stopped before it stored its
	// reply: either way the work may have run, so it is never run again under this key.
	if strict && found && before.Status == 0 {
		release()
		if before.Fingerprint != held.finger {
			return nil, false, conflict
		}
		return nil, false, &failure{Status: http.StatusConflict, Kind: invalidRequest, Code: "unknown_execution",
			Message: "An earlier request with this Idempotency-Key started and did not store a reply, so it may have run. It is not run again. " +
				"Read the session to see what happened, or send the request with a new key."}
	}
	if strict {
		if err := a.keep(cfg, func(state *kept) {
			state.Replays[held.slot] = replay{Fingerprint: held.finger, Instance: a.instance, At: time.Now()}
		}); err != nil {
			release()
			return nil, false, err
		}
	}
	return held, false, nil
}

// respondKept writes a stored JSON reply with its status and headers.
func respondKept(w http.ResponseWriter, found replay) {
	for name, value := range found.Headers {
		w.Header().Set(name, value)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(found.Status)
	w.Write(found.Body)
}

// once answers a keyed non-streaming request at most once: an exact retry gets the stored reply before work runs, and work's 2xx reply
// is stored for later retries.
func (a *API) once(w http.ResponseWriter, r *http.Request, cfg *config.Config, what string, raw []byte, strict bool,
	work func(held *claim) (int, map[string]string, any, error)) error {
	held, done, err := a.reserve(r, cfg, what, raw, strict, "admission_conflict", func(found replay) { respondKept(w, found) })
	if err != nil || done {
		return err
	}
	defer held.drop()
	status, headers, answer, err := work(held)
	if err != nil {
		return err
	}
	body, err := json.Marshal(answer)
	if err != nil {
		return err
	}
	if headers == nil {
		headers = map[string]string{}
	}
	held.settle(status, headers, body)
	respondKept(w, replay{Status: status, Headers: headers, Body: body})
	return nil
}

// take acquires the in-flight lock for flight, or reports done when kept finds a stored result. kept runs while the lock is held, so a
// request that settled between another caller's check and its lock is always seen and never answered twice.
func (a *API) take(ctx context.Context, flight string, kept func() bool) (release func(), done bool, err error) {
	for {
		a.mu.Lock()
		going, busy := a.flights[flight]
		if !busy {
			going = make(chan struct{})
			a.flights[flight] = going
		}
		a.mu.Unlock()
		if busy {
			select {
			case <-going:
				continue
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
		}
		release = func() {
			a.mu.Lock()
			delete(a.flights, flight)
			a.mu.Unlock()
			close(going)
		}
		if kept() {
			release()
			return nil, true, nil
		}
		return release, false, nil
	}
}
