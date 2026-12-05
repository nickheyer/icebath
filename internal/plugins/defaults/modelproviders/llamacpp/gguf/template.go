package gguf

import (
	"crypto/sha256"
	"slices"
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/tokenizers/chat"
)

// Abilities is what a chat template does with what a request hands it, found by rendering the template with and without each value and
// comparing the text. Known is false when the template is missing or does not render.
type Abilities struct {
	Known bool `json:"known,omitempty"`
	// Tools reports that the template writes the definitions of the tools a request offers.
	Tools bool `json:"tools,omitempty"`
	// Thinks reports that the template takes a switch of thinking, an effort, or the reasoning of an earlier reply.
	Thinks bool `json:"thinks,omitempty"`
	// Toggle reports that the template renders differently with enable_thinking on and off.
	Toggle bool `json:"toggle,omitempty"`
	// Efforts lists the values of reasoning_effort, weakest first, that change what the template renders.
	Efforts []string `json:"efforts,omitempty"`
}

// probeMark is text the probes put in a conversation and look for in what the template renders.
const probeMark = "icebath-probe-7f3a"

var probed sync.Map

// Probe returns what the chat template takes, from renders of a short conversation: with a tool offered, with thinking switched on and
// off, with each effort of the ladder and with one no template knows, and with the reasoning of an earlier reply. The result is kept for
// each template text.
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
	render := func(c chat.Conversation) (string, bool) {
		if c.Messages == nil {
			c.Messages = messages
		}
		c.AddGenerationPrompt = c.Messages[len(c.Messages)-1]["role"] != "assistant"
		out, err := t.Conversation(c)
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
