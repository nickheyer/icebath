package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/a2a/cardsig"
	a2aconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/a2a/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// byUser is the A2A message role used for outbound requests sent to peers.
const byUser = "ROLE_USER"

// InputRequired is the A2A task state indicating the peer needs more input.
const InputRequired = inputRequired

// cardLimit bounds agent card discovery requests; answerLimit caps response body size.
const (
	cardLimit   = 30 * time.Second
	answerLimit = 32 << 20
)

// records persists A2A conversation logs and audit entries under the profile directory.
type records struct {
	cfg    *config.Config
	folder string
}

// recordsOf returns the records store for cfg's active profile.
func recordsOf(cfg *config.Config) records {
	return records{cfg: cfg, folder: gateway.Folder(cfg, a2aconfig.Name)}
}

// audit appends an inbound or outbound A2A transaction summary to audit.jsonl.
func (r records) audit(direction, peer, task, summary string) {
	line, _ := json.Marshal(object{"ts": float64(time.Now().UnixNano()) / 1e9, "direction": direction, "peer": peer, "task_id": task,
		"summary": strs.Clip(summary, 500)})
	r.append(filepath.Join(r.folder, "audit.jsonl"), line)
}

// path returns the sanitized JSONL file path for a conversation context ID.
func (r records) path(talk string) string {
	return filepath.Join(r.folder, "conversations", strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, talk)+".jsonl")
}

// keep appends a conversation message to its JSONL transcript. input is the admission ID of an accepted inbound request, and state is
// the task state the message leaves, both recorded so a resend of the same message is recognized and answered as the task stood after
// a restart. A message with no text is kept only when it records a state.
func (r records) keep(talk, role, said, task, input, state string) {
	if said == "" && state == "" {
		return
	}
	entry := object{"ts": stamp(time.Now()), "context_id": talk, "role": role, "text": said, "task_id": task}
	if input != "" {
		entry["input_id"] = input
	}
	if state != "" {
		entry["state"] = state
	}
	line, _ := json.Marshal(entry)
	r.append(r.path(talk), line)
}

// admitted looks an inbound request up by its admission ID in talk's transcript. It reports whether the request was accepted, and the
// state and reply its task ended with when the agent's reply was recorded.
func (r records) admitted(talk, input string) (bool, string, string) {
	raw, err := os.ReadFile(r.path(talk))
	if err != nil {
		return false, "", ""
	}
	accepted, task := false, ""
	for line := range bytes.SplitSeq(raw, []byte{'\n'}) {
		var kept struct {
			Role  string `json:"role"`
			Text  string `json:"text"`
			Task  string `json:"task_id"`
			Input string `json:"input_id"`
			State string `json:"state"`
		}
		if json.Unmarshal(line, &kept) != nil {
			continue
		}
		switch {
		case !accepted && kept.Input == input:
			accepted, task = true, kept.Task
		case accepted && kept.Role == "agent" && kept.Task == task:
			state := kept.State
			if state == "" && kept.Text != "" {
				state = completed
			}
			return true, state, kept.Text
		}
	}
	return accepted, "", ""
}

// append creates parent directories if needed and appends line to path, after closing off a line a process died partway through
// writing, so line is read on its own.
func (r records) append(path string, line []byte) {
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	var file *os.File
	if err == nil {
		file, err = fsx.OpenRecords(path, 0o600, '\n')
	}
	if err == nil {
		_, err = file.Write(append(line, '\n'))
		if closed := file.Close(); err == nil {
			err = closed
		}
	}
	if err != nil {
		log.Debug().Str("profile", r.cfg.Profile()).Err(err).Msg("Failed to write A2A conversation record")
	}
}

// redacted scrubs secrets, bearer tokens, phone numbers, and email addresses from text before sending to remote peers.
func (r records) redacted(said string) string {
	if said == "" {
		return said
	}
	return emailAddress().ReplaceAllLiteralString(redact.Egress(r.cfg.Profile(), said, false, false), "[redacted-email]")
}

// conversations returns sorted context IDs of persisted A2A conversations.
func (r records) conversations() []string {
	entries, err := os.ReadDir(filepath.Join(r.folder, "conversations"))
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range entries {
		if name, kept := strings.CutSuffix(entry.Name(), ".jsonl"); kept && name != "" {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// Line represents a single persisted A2A conversation message.
type Line struct {
	Role, Text string
}

// conversation returns up to limit recent messages for talk.
func (r records) conversation(talk string, limit int) []Line {
	raw, err := os.ReadFile(r.path(talk))
	if err != nil || !utf8.Valid(raw) {
		return nil
	}
	var out []Line
	for _, line := range strings.Split(strings.TrimPrefix(string(raw), "\xef\xbb\xbf"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var kept struct {
			Role string `json:"role"`
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(line), &kept) == nil && kept.Text != "" {
			out = append(out, Line{Role: strs.Filled(kept.Role, "?"), Text: kept.Text})
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// Conversations returns sorted context IDs of persisted A2A conversations for cfg.
func Conversations(cfg *config.Config) []string { return recordsOf(cfg).conversations() }

// Conversation returns up to limit recent messages for talk in cfg.
func Conversation(cfg *config.Config, talk string, limit int) []Line {
	return recordsOf(cfg).conversation(talk, limit)
}

// Peer describes a configured or ad-hoc remote A2A peer agent.
type Peer struct {
	Name, URL, Token, Tenant string
	// Written holds the unexpanded URL from config so user-facing messages never leak env var values.
	Written      string
	Timeout      time.Duration
	Capabilities []string
}

// Peers returns all configured A2A peers sorted by name.
func Peers(cfg *config.Config) []Peer {
	named, _ := cfg.Get(a2aconfig.Agents).(map[string]any)
	written, _ := cfg.Written(a2aconfig.Agents).(map[string]any)
	out := make([]Peer, 0, len(named))
	for name, value := range named {
		entry, _ := value.(map[string]any)
		shown, _ := written[name].(map[string]any)
		peer := Peer{Name: name, URL: strings.TrimSpace(text(entry[a2aconfig.AgentURL])), Token: strings.TrimSpace(text(entry[a2aconfig.AgentToken])),
			Tenant: strings.TrimSpace(text(entry[a2aconfig.AgentTenant])), Written: strings.TrimSpace(text(shown[a2aconfig.AgentURL])),
			Timeout: a2aconfig.DefaultAgentTimeout}
		if length, ok := config.Length(entry[a2aconfig.AgentTimeout], time.Second); ok && length > 0 {
			peer.Timeout = length
		}
		switch listed := entry[a2aconfig.AgentCapabilities].(type) {
		case []any:
			for _, each := range listed {
				if word := strings.TrimSpace(text(each)); word != "" {
					peer.Capabilities = append(peer.Capabilities, word)
				}
			}
		case []string:
			for _, each := range listed {
				if word := strings.TrimSpace(each); word != "" {
					peer.Capabilities = append(peer.Capabilities, word)
				}
			}
		case string:
			for _, each := range strings.Split(listed, ",") {
				if word := strings.TrimSpace(each); word != "" {
					peer.Capabilities = append(peer.Capabilities, word)
				}
			}
		}
		out = append(out, peer)
	}
	slices.SortFunc(out, func(a, b Peer) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// PeerOf resolves agent as an HTTP(S) URL or a configured peer name.
func PeerOf(cfg *config.Config, agent string) (Peer, bool) {
	if strings.HasPrefix(agent, "http://") || strings.HasPrefix(agent, "https://") {
		return Peer{Name: agent, URL: agent, Timeout: a2aconfig.DefaultAgentTimeout}, true
	}
	for _, peer := range Peers(cfg) {
		if peer.Name == agent {
			return peer, peer.URL != ""
		}
	}
	return Peer{}, false
}

// Status represents an HTTP error response from a remote A2A peer.
type Status struct {
	Code   int
	Reason string
}

func (e *Status) Error() string { return fmt.Sprintf("HTTP %d: %s", e.Code, e.Reason) }

// Refused represents a JSON-RPC error returned by a remote A2A peer.
type Refused struct {
	Said string
}

func (e *Refused) Error() string { return e.Said }

// Shown returns the displayable peer URL, preserving unexpanded config references.
func (p Peer) Shown() string {
	if p.Written != "" {
		return p.Written
	}
	return p.URL
}

// said rewrites address using Written when Written contains an unexpanded reference.
func (p Peer) said(address string) string {
	base, written := strings.TrimRight(p.URL, "/"), strings.TrimRight(p.Written, "/")
	if written == "" || written == base {
		return address
	}
	if rest, ok := strings.CutPrefix(address, base); ok {
		return written + rest
	}
	return written
}

// fetch performs a JSON HTTP request against address and returns the decoded response.
func (p Peer) fetch(ctx context.Context, cfg *config.Config, method, address string, limit time.Duration, body any) (any, error) {
	raw, err := p.request(ctx, cfg, method, address, limit, body)
	if err != nil {
		return nil, err
	}
	var answer any
	if err := json.Unmarshal(raw, &answer); err != nil {
		return nil, fmt.Errorf("peer response is not JSON: %w", err)
	}
	return answer, nil
}

// request performs a JSON HTTP request against address and returns the raw response body, checked to be UTF-8 text.
func (p Peer) request(ctx context.Context, cfg *config.Config, method, address string, limit time.Duration, body any) ([]byte, error) {
	var sent io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		sent = bytes.NewReader(data)
	}
	parsed, err := url.Parse(address)
	if err == nil && (parsed.Scheme != "http" && parsed.Scheme != "https" || parsed.Host == "") {
		err = errors.New("URL must use http or https with a host")
	}
	if err != nil {
		return nil, fmt.Errorf("invalid peer URL %q: %w", p.said(address), httpx.Unaddressed(err))
	}
	asking, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	request, err := http.NewRequestWithContext(asking, method, address, sent)
	if err != nil {
		return nil, fmt.Errorf("invalid peer URL %q: %w", p.said(address), httpx.Unaddressed(err))
	}
	if p.Token != "" {
		request.Header.Set("Authorization", "Bearer "+p.Token)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("A2A-Version", protocolVersion)
	}
	response, err := httpx.Client(gateway.Env(cfg), limit).Do(request)
	if err != nil {
		// Preserve unexpanded config references in network error messages.
		if shown := p.said(address); shown != address {
			return nil, fmt.Errorf("%s %q: %w", method, shown, httpx.Unaddressed(err))
		}
		return nil, err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, answerLimit))
	if err != nil {
		return nil, fmt.Errorf("read peer response: %w", err)
	}
	if response.StatusCode >= 400 {
		return nil, &Status{Code: response.StatusCode, Reason: strs.Filled(http.StatusText(response.StatusCode), response.Status)}
	}
	if !utf8.Valid(raw) {
		return nil, errors.New("peer response is not text")
	}
	return raw, nil
}

// CardRefused reports a peer Agent Card that failed signature verification, so its endpoints and skills must not be used.
type CardRefused struct {
	Reason string
}

func (e *CardRefused) Error() string { return "Agent Card rejected: " + e.Reason }

// trustCard checks a peer's card as served (nil when it could not be fetched) against the profile's trusted signers.
func trustCard(cfg *config.Config, raw []byte) (bool, string) {
	signers, err := cardsig.Load(cfg.GetString(a2aconfig.TrustedSigners))
	if err != nil {
		log.Warn().Str("profile", cfg.Profile()).Err(err).Msg("A2A trusted signers are unusable, so no card signature can be verified")
	}
	return cardsig.Check(raw, signers, cfg.GetBool(a2aconfig.RequireSignature))
}

// Card fetches the remote peer's A2A Agent Card, falling back to the legacy .well-known/agent.json path, and refuses it with a
// *CardRefused when its signature does not verify against the profile's trusted signers.
func (p Peer) Card(ctx context.Context, cfg *config.Config, limit time.Duration) (map[string]any, error) {
	base := strings.TrimRight(p.URL, "/")
	raw, err := p.request(ctx, cfg, http.MethodGet, base+"/.well-known/agent-card.json", limit, nil)
	if status, answered := errors.AsType[*Status](err); answered && status.Code == http.StatusNotFound {
		raw, err = p.request(ctx, cfg, http.MethodGet, base+"/.well-known/agent.json", limit, nil)
	}
	if err != nil {
		return nil, err
	}
	var card map[string]any
	if err := json.Unmarshal(raw, &card); err != nil || card == nil {
		return nil, errors.New("agent card must be a JSON object")
	}
	if trusted, reason := trustCard(cfg, raw); !trusted {
		return nil, &CardRefused{Reason: reason}
	}
	return card, nil
}

// rpcInterface returns the JSON-RPC interface entry from card, or nil if absent.
func rpcInterface(card map[string]any) map[string]any {
	ways, _ := card["supportedInterfaces"].([]any)
	for _, each := range ways {
		if way, ok := each.(map[string]any); ok && way["protocolBinding"] == "JSONRPC" && text(way["url"]) != "" {
			return way
		}
	}
	return nil
}

// Endpoint returns the JSON-RPC URL from card, falling back to card["url"] or address.
func Endpoint(address string, card map[string]any) string {
	if way := rpcInterface(card); way != nil {
		return text(way["url"])
	}
	if named := text(card["url"]); named != "" {
		return named
	}
	return strings.TrimRight(address, "/")
}

// Reply holds the peer's response text, context ID, and task state.
type Reply struct {
	Text, Context, State string
}

// replied extracts display text from a peer task's artifacts or status message.
func replied(payload any) string {
	answer, ok := payload.(map[string]any)
	if !ok {
		if payload == nil {
			return ""
		}
		return fmt.Sprint(payload)
	}
	made, _ := answer["artifacts"].([]any)
	for _, each := range made {
		if artifact, ok := each.(map[string]any); ok {
			if words := said(artifact); words != "" {
				return words
			}
		}
	}
	status, _ := answer["status"].(map[string]any)
	if message, ok := status["message"].(map[string]any); ok {
		return said(message)
	}
	return said(answer)
}

// Ask sends a task to peer after redacting secrets, persisting both request and reply under talk.
func (s *Agents) Ask(ctx context.Context, cfg *config.Config, p Peer, message, talk string) (Reply, error) {
	kept, counted := recordsOf(cfg), s.counted(cfg)
	// Discover the endpoint from the card when it is available, falling back to the configured URL. A card that fails signature
	// verification blocks the call, and so does a card that cannot be fetched when signed cards are required: the configured URL is not
	// an authenticated fallback.
	card, err := p.Card(ctx, cfg, min(p.Timeout, cardLimit))
	if refused, ok := errors.AsType[*CardRefused](err); ok {
		return Reply{}, fmt.Errorf("Peer %q %w", p.Name, refused)
	}
	if err != nil {
		if trusted, reason := trustCard(cfg, nil); !trusted {
			return Reply{}, fmt.Errorf("Peer %q %w", p.Name, &CardRefused{Reason: reason})
		}
	}
	if talk == "" {
		talk = fresh("ctx")
	}
	safe := kept.redacted(message)
	asked := textMessage(safe, talk)
	asked["role"] = byUser
	params := object{"message": asked}
	tenant := p.Tenant
	if way := rpcInterface(card); way != nil && text(way["tenant"]) != "" {
		tenant = text(way["tenant"])
	}
	if tenant != "" {
		params["tenant"] = tenant
	}
	id := fresh("task")
	kept.audit("outbound", p.Name, id, safe)
	kept.keep(talk, "user", safe, id, "", "")
	counted.outbound.Add(1)
	answer, err := p.fetch(ctx, cfg, http.MethodPost, Endpoint(p.URL, card), p.Timeout, object{"jsonrpc": "2.0", "id": id, "method": "SendMessage",
		"params": params})
	if err != nil {
		return Reply{}, err
	}
	envelope, ok := answer.(map[string]any)
	if !ok {
		return Reply{}, errors.New("peer response is not an object")
	}
	if problem, refused := envelope["error"]; refused && problem != nil {
		why := fmt.Sprint(problem)
		if told, ok := problem.(map[string]any); ok && told["message"] != nil {
			why = fmt.Sprint(told["message"])
		}
		return Reply{}, &Refused{Said: fmt.Sprintf("Peer %q returned an error: %s", p.Name, why)}
	}
	// Unwrap result.task or result.message when wrapped in a response envelope.
	payload := envelope["result"]
	if wrapped, ok := payload.(map[string]any); ok {
		if held, ok := wrapped["task"].(map[string]any); ok {
			payload = held
		} else if sent, ok := wrapped["message"].(map[string]any); ok {
			payload = sent
		}
	}
	reply := Reply{Text: replied(payload), Context: talk}
	if told, ok := payload.(map[string]any); ok {
		if theirs := text(told["contextId"]); theirs != "" {
			reply.Context = theirs
		}
		status, _ := told["status"].(map[string]any)
		reply.State = text(status["state"])
	}
	kept.keep(reply.Context, "agent", reply.Text, id, "", reply.State)
	counted.inbound.Add(1)
	return reply, nil
}
