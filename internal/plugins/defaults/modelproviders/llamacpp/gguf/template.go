package gguf

import (
	"crypto/sha256"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/tokenizers/chat"
)

// Abilities describes chat template capabilities detected by rendering test inputs.
type Abilities struct {
	Known bool `json:"known,omitempty"`
	// True when the template renders tool definitions.
	Tools bool `json:"tools,omitempty"`
	// True when the template supports thinking toggles, effort levels, or prior reasoning content.
	Thinks bool `json:"thinks,omitempty"`
	// True when enable_thinking changes rendered output.
	Toggle bool `json:"toggle,omitempty"`
	// Supported reasoning_effort values in ascending order.
	Efforts []string `json:"efforts,omitempty"`
}

// probeMark is a sentinel string injected during template capability probing.
const probeMark = "icebath-probe-7f3a"

var probed sync.Map

// Probe inspects template by rendering test conversations and caches results by template hash.
func Probe(template string) Abilities {
	if template == "" {
		return Abilities{}
	}
	key := sha256.Sum256([]byte(template))
	if held, ok := probed.Load(key); ok {
		return held.(Abilities)
	}
	a := probe(template)
	probed.Store(key, a)
	return a
}

func probe(source string) Abilities {
	t, err := chat.Parse(source, chat.HuggingFace)
	if err != nil {
		return Abilities{}
	}
	messages := []map[string]any{{"role": "system", "content": "s"}, {"role": "user", "content": "u"}}
	// Stop probing once a render hits the time or step limit, keeping whatever capabilities were detected so far.
	spent := false
	render := func(c chat.Conversation) (string, bool) {
		if spent {
			return "", false
		}
		if c.Messages == nil {
			c.Messages = messages
		}
		c.AddGenerationPrompt = c.Messages[len(c.Messages)-1]["role"] != "assistant"
		out, err := t.Conversation(c)
		spent = errors.Is(err, chat.ErrLimit)
		return out, err == nil
	}
	plain, ok := render(chat.Conversation{})
	if !ok {
		messages = messages[1:]
		if plain, ok = render(chat.Conversation{}); !ok {
			return Abilities{}
		}
	}
	a := Abilities{Known: true}
	tool := map[string]any{"type": "function", "function": map[string]any{"name": probeMark, "description": "d",
		"parameters": map[string]any{"type": "object", "properties": map[string]any{}}}}
	if out, ok := render(chat.Conversation{Tools: []map[string]any{tool}}); ok && out != plain && strings.Contains(out, probeMark) {
		a.Tools = true
	}
	on, onOK := render(chat.Conversation{Extra: map[string]any{"enable_thinking": true}})
	off, offOK := render(chat.Conversation{Extra: map[string]any{"enable_thinking": false}})
	a.Toggle = onOK && offOK && on != off
	unknown, unknownOK := render(chat.Conversation{Extra: map[string]any{"reasoning_effort": probeMark}})
	for _, effort := range provider.Ladder {
		out, ok := render(chat.Conversation{Extra: map[string]any{"reasoning_effort": effort}})
		if ok && (!unknownOK || out != unknown) && !slices.Contains(a.Efforts, effort) {
			a.Efforts = append(a.Efforts, effort)
		}
	}
	replays := false
	for _, field := range []string{"reasoning_content", "thinking"} {
		reply := map[string]any{"role": "assistant", "content": "a", field: probeMark}
		for _, history := range [][]map[string]any{append(slices.Clone(messages), reply),
			append(slices.Clone(messages), reply, map[string]any{"role": "user", "content": "v"})} {
			if out, ok := render(chat.Conversation{Messages: history}); ok && strings.Contains(out, probeMark) {
				replays = true
			}
		}
	}
	a.Thinks = a.Toggle || len(a.Efforts) > 0 || replays
	return a
}
