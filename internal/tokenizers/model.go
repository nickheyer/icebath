package tokenizers

import (
	"crypto/sha256"
	"encoding/json"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	tokenize "github.com/nickheyer/icebath/v2/pkg/tokenizers"
	"github.com/nickheyer/icebath/v2/pkg/tokenizers/chat"
)

// A loaded tokenizer with what frames a request for its model
type Model struct {
	name     string
	tok      tokenize.Tokenizer
	chat     Chat
	template *chat.Template
	// Special tokens a chat template reads by name, such as bos_token
	tokens map[string]string
	// OpenAI's cookbook constants for tool definitions: a function's start, its properties' start, each property, an enum's start, each
	// enum item, the definitions' end
	tools [6]int
	memo  *memo
}

// What the model counts with
func (m *Model) Name() string { return m.name }

// The tokenizer itself
func (m *Model) Tokenizer() tokenize.Tokenizer { return m.tok }

// Counts of texts kept by their digest, at most a bound of them, the oldest half dropped past it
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

// Tokens of a text, special tokens written in it read as themselves when specials is set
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

// Tokens of a text as the model reads it inside a message: special tokens written in it read as text, nothing added around it
func (m *Model) Text(text string) int {
	return m.count(text, false)
}

// Tokens of messages as the provider is sent them, the framing of the model's chat format with them, priced as Request prices them
func (m *Model) Messages(messages []*sessionsv1.Message, image int, replayed []int) int {
	return m.Request(Request{Messages: messages}, image, replayed)
}

// Tokens of a request: the system prompt, the messages and the tool definitions as the model's chat format frames them, each picture at the
// image price and the reasoning the messages replay as replayed gives it, aligned with them. nil counts the reasoning of the newest reply as
// the chat format frames it
func (m *Model) Request(r Request, image int, replayed []int) int {
	if len(replayed) != len(r.Messages) {
		replayed = nil
	}
	r.Messages = contexts.Unreasoned(r.Messages, replayed)
	return m.framed(r) + contexts.Pictures(r.Messages)*max(image, 0) + summed(replayed)
}

// Sum of the numbers, none below zero counted
func summed(numbers []int) int {
	total := 0
	for _, n := range numbers {
		total += max(n, 0)
	}
	return total
}

// Tokens of a request as the model's chat format frames it, its pictures left out
func (m *Model) framed(r Request) int {
	switch {
	case m.chat == Template && m.template != nil:
		if text, err := m.template.Conversation(chat.Conversation{Messages: templateMessages(r), Tools: r.Tools, AddGenerationPrompt: true,
			Tokens: m.tokens}); err == nil {
			return m.count(text, true)
		}
	case m.chat == OpenAI:
		return m.openAI(r)
	}
	return m.plain(r)
}

// The text of each part alone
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

// The count OpenAI's cookbook gives for its chat models: three tokens a message besides its role and content, one more for a name, a
// call's name and arguments counted as text, three priming the reply, and the cookbook's rule for tool definitions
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

// The messages of a request as chat templates read them, the way transformers hands a conversation to apply_chat_template: the system
// prompt first, an assistant's calls under tool_calls with their arguments as objects, a tool's result with the call it answers, the
// newest assistant's reasoning as reasoning_content, pictures as image parts before the text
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

// The longest start of a text within that many tokens, as the model counts it alone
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

// The longest end of a text within that many tokens, as the model counts it alone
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
