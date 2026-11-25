// Package chat renders the chat templates models ship, the Jinja Hugging Face tokenizer configs and GGUF files carry, into the text a
// conversation is sent to the model as: the template language with the filters, tests, methods and globals these templates use
package chat

import (
	"maps"
	"strings"
	"time"
)

// A parsed template
type Template struct {
	nodes []node
}

// The template of a source, its whitespace treated as the options say
func Parse(source string, opts Options) (*Template, error) {
	chunks, err := scan(source, opts)
	if err != nil {
		return nil, err
	}
	nodes, err := parseTemplate(chunks)
	if err != nil {
		return nil, err
	}
	return &Template{nodes: nodes}, nil
}

// The text the template renders with the variables, Go values of JSON's kinds
func (t *Template) Render(vars map[string]any) (string, error) {
	return t.render(vars, time.Now)
}

func (t *Template) render(vars map[string]any, now func() time.Time) (string, error) {
	scope := map[string]any{}
	for k, v := range vars {
		scope[k] = FromGo(v)
	}
	r := &renderer{scopes: []map[string]any{scope}, out: []*strings.Builder{{}}, now: now}
	r.globals = r.builtins()
	if err := r.run(t.nodes); err != nil {
		return "", err
	}
	return r.out[0].String(), nil
}

// What a conversation is rendered with, as transformers' apply_chat_template hands it to a template
type Conversation struct {
	// The messages, each with its role, content, and for an assistant's its tool calls, for a tool's result the call it answers
	Messages []map[string]any
	// Definitions of the tools the model may call, as JSON schemas of functions
	Tools []map[string]any
	// The template ends with what opens the assistant's reply
	AddGenerationPrompt bool
	// Special tokens by name, such as bos_token and eos_token
	Tokens map[string]string
	// Further variables a template reads, such as enable_thinking
	Extra map[string]any
	// The time strftime_now tells, the present when zero
	Now time.Time
}

// The text of a conversation as the template renders it
func (t *Template) Conversation(c Conversation) (string, error) {
	vars := map[string]any{"messages": anySlice(c.Messages), "add_generation_prompt": c.AddGenerationPrompt}
	if len(c.Tools) > 0 {
		vars["tools"] = anySlice(c.Tools)
	}
	for k, v := range c.Tokens {
		vars[k] = v
	}
	maps.Copy(vars, c.Extra)
	now := time.Now
	if !c.Now.IsZero() {
		now = func() time.Time { return c.Now }
	}
	return t.render(vars, now)
}

func anySlice(items []map[string]any) []any {
	out := make([]any, len(items))
	for i, item := range items {
		out[i] = item
	}
	return out
}
