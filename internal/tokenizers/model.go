package tokenizers

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	tokenize "github.com/lotekrelay/icebath/v2/pkg/tokenizers"
	"github.com/lotekrelay/icebath/v2/pkg/tokenizers/chat"
)

// Model pairs a loaded tokenizer with chat-framing configuration and a token-count cache.
type Model struct {
	name     string
	tok      tokenize.Tokenizer
	chat     Chat
	template *chat.Template
	// Set after a chat template render exceeds a budget limit so subsequent requests skip the template.
	spent atomic.Bool
	// Special tokens exposed to chat templates by name (for example, bos_token).
	tokens map[string]string
	// OpenAI cookbook token overhead constants for tool definitions (funcInit, propInit, propKey, enumInit, enumItem, funcEnd).
	tools [6]int
	memo  *memo
}

// Name returns the tokenizer's identifier.
func (m *Model) Name() string { return m.name }

// Tokenizer returns the underlying tokenizer instance.
func (m *Model) Tokenizer() tokenize.Tokenizer { return m.tok }

// memo caches token counts keyed by SHA-256 digest, evicting the oldest half when memoSize is reached.
type memo struct {
	mu     sync.Mutex
	counts map[[32]byte]int
	order  [][32]byte
}

const memoSize = 50_000

func newMemo() *memo { return &memo{counts: map[[32]byte]int{}} }

func (m *memo) Get(key string) (int, bool) {
	sum := sha256.Sum256([]byte(key))
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.counts[sum]
	return n, ok
}

func (m *memo) Put(key string, n int) {
	sum := sha256.Sum256([]byte(key))
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.counts[sum]; ok {
		return
	}
	if len(m.order) >= memoSize {
		for _, old := range m.order[:memoSize/2] {
			delete(m.counts, old)
		}
		m.order = append([][32]byte(nil), m.order[memoSize/2:]...)
	}
	m.counts[sum] = n
	m.order = append(m.order, sum)
}

// count returns the token count for text, treating special token literals as special tokens when specials is true.
func (m *Model) count(text string, specials bool) int {
	if text == "" {
		return 0
	}
	opts := tokenize.Options{Specials: specials}
	if s, ok := m.tok.(tokenize.Stretcher); ok {
		if n, err := s.Tally(text, opts, m.memo); err == nil {
			return n
		}
	}
	key := "text|" + boolWord(specials) + "|" + text
	if n, ok := m.memo.Get(key); ok {
		return n
	}
	n, err := m.tok.Count(text, opts)
	if err != nil {
		return contexts.EstimateText(text)
	}
	m.memo.Put(key, n)
	return n
}

func boolWord(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// Text returns the raw token count for text without message framing or special token parsing.
func (m *Model) Text(text string) int {
	return m.count(text, false)
}

// Messages returns the framed token count for messages, applying image and replayed reasoning token counts.
func (m *Model) Messages(messages []*sessionsv1.Message, image int, replayed []int) int {
	return m.Request(Request{Messages: messages}, image, replayed)
}

// Request returns the total token count for r, including chat framing, per-image costs, and replayed reasoning tokens.
// When replayed is nil, only the latest assistant message's reasoning is counted by the chat formatter.
func (m *Model) Request(r Request, image int, replayed []int) int {
	if len(replayed) != len(r.Messages) {
		replayed = nil
	}
	r.Messages = contexts.Unreasoned(r.Messages, replayed)
	return m.framed(r) + contexts.Pictures(r.Messages)*max(image, 0) + summed(replayed)
}

// summed returns the sum of non-negative integers in numbers.
func summed(numbers []int) int {
	total := 0
	for _, n := range numbers {
		total += max(n, 0)
	}
	return total
}

// framed returns the token count for r using the model's configured chat format, excluding image costs.
func (m *Model) framed(r Request) int {
	switch {
	case m.chat == Template && m.template != nil && !m.spent.Load():
		text, err := m.template.Conversation(chat.Conversation{Messages: templateMessages(r), Tools: r.Tools, AddGenerationPrompt: true,
			Tokens: m.tokens})
		if err == nil {
			return m.count(text, true)
		}
		// Once a template hits a budget limit, disable it so subsequent counts do not repeatedly exhaust the timeout.
		if errors.Is(err, chat.ErrLimit) && m.spent.CompareAndSwap(false, true) {
			log.Warn().Err(err).Str("tokenizer", m.name).Msg("Tokenizer chat template exceeded a rendering limit, " +
				"falling back to plain token counting")
		}
	case m.chat == OpenAI:
		return m.openAI(r)
	}
	return m.plain(r)
}

// plain counts tokens for each request component individually without chat framing overhead.
func (m *Model) plain(r Request) int {
	n := m.Text(r.System)
	for _, msg := range r.Messages {
		n += m.Text(contexts.Text(msg))
		for _, call := range msg.GetToolCalls() {
			n += m.Text(call.GetName()) + m.Text(call.GetArguments())
		}
	}
	if len(r.Tools) > 0 {
		data, _ := json.Marshal(r.Tools)
		n += m.Text(string(data))
	}
	return n
}

// openAI counts request tokens using the OpenAI cookbook formula for messages, reply priming, and tool schemas.
func (m *Model) openAI(r Request) int {
	n := 0
	message := func(role, content, name string) {
		n += 3 + m.Text(role) + m.Text(content)
		if name != "" {
			n += 1 + m.Text(name)
		}
	}
	if r.System != "" {
		message("system", r.System, "")
	}
	for _, msg := range r.Messages {
		name := ""
		if msg.GetRole() == sessionsv1.Role_ROLE_TOOL {
			name = msg.GetToolName()
		}
		message(contexts.Role(msg), contexts.Text(msg), name)
		for _, call := range msg.GetToolCalls() {
			n += m.Text(call.GetName()) + m.Text(call.GetArguments())
		}
	}
	n += 3
	if len(r.Tools) == 0 {
		return n
	}
	funcInit, propInit, propKey, enumInit, enumItem, funcEnd := m.tools[0], m.tools[1], m.tools[2], m.tools[3], m.tools[4], m.tools[5]
	for _, tool := range r.Tools {
		function, _ := tool["function"].(map[string]any)
		if function == nil {
			function = tool
		}
		n += funcInit
		fname, _ := function["name"].(string)
		desc, _ := function["description"].(string)
		n += m.Text(fname + ":" + strings.TrimSuffix(desc, "."))
		params, _ := function["parameters"].(map[string]any)
		props, _ := params["properties"].(map[string]any)
		if len(props) == 0 {
			continue
		}
		n += propInit
		for key, raw := range props {
			n += propKey
			prop, _ := raw.(map[string]any)
			kind, _ := prop["type"].(string)
			pdesc, _ := prop["description"].(string)
			if enum, ok := prop["enum"].([]any); ok {
				n += enumInit
				for _, item := range enum {
					s, _ := item.(string)
					n += enumItem + m.Text(s)
				}
			}
			n += m.Text(key + ":" + kind + ":" + strings.TrimSuffix(pdesc, "."))
		}
	}
	return n + funcEnd
}

// templateMessages converts r into the message list expected by apply_chat_template, including tool calls, images, and the latest reasoning.
func templateMessages(r Request) []map[string]any {
	var out []map[string]any
	if r.System != "" {
		out = append(out, map[string]any{"role": "system", "content": r.System})
	}
	newest := -1
	for i := len(r.Messages) - 1; i >= 0; i-- {
		if r.Messages[i].GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
			newest = i
			break
		}
	}
	for i, msg := range r.Messages {
		entry := map[string]any{"role": contexts.Role(msg)}
		text := contexts.Text(msg)
		if media := msg.GetMedia(); len(media) > 0 {
			var parts []any
			for range media {
				parts = append(parts, map[string]any{"type": "image"})
			}
			parts = append(parts, map[string]any{"type": "text", "text": text})
			entry["content"] = parts
		} else {
			entry["content"] = text
		}
		if calls := msg.GetToolCalls(); len(calls) > 0 {
			var listed []any
			for _, call := range calls {
				var args any = call.GetArguments()
				var parsed map[string]any
				if json.Unmarshal([]byte(call.GetArguments()), &parsed) == nil {
					args = parsed
				}
				listed = append(listed, map[string]any{"id": call.GetId(), "type": "function",
					"function": map[string]any{"name": call.GetName(), "arguments": args}})
			}
			entry["tool_calls"] = listed
		}
		if msg.GetRole() == sessionsv1.Role_ROLE_TOOL {
			entry["tool_call_id"] = msg.GetToolCallId()
			if name := msg.GetToolName(); name != "" {
				entry["name"] = name
			}
		}
		if i == newest && msg.GetReasoning() != "" {
			entry["reasoning_content"] = msg.GetReasoning()
		}
		out = append(out, entry)
	}
	return out
}

// Head returns the longest prefix of text fitting within the given token budget.
func (m *Model) Head(text string, tokens int) string {
	if tokens <= 0 {
		return ""
	}
	e, err := m.tok.Encode(text, tokenize.Options{})
	if err != nil || e.Len() <= tokens {
		return text
	}
	end := e.Prefix(tokens)
	for end > 0 && end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}

// Tail returns the longest suffix of text fitting within the given token budget.
func (m *Model) Tail(text string, tokens int) string {
	if tokens <= 0 {
		return ""
	}
	e, err := m.tok.Encode(text, tokenize.Options{})
	if err != nil || e.Len() <= tokens {
		return text
	}
	start := e.Suffix(tokens, len(text))
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	return text[start:]
}
