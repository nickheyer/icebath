// Package chat renders Jinja chat templates from Hugging Face tokenizer configs and GGUF files into model prompt strings.
package chat

import (
	"maps"
	"strings"
	"time"
)

// Template is a parsed Jinja chat template.
type Template struct {
	nodes []node
}

// Parse compiles a Jinja chat template source with whitespace behavior controlled by opts.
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

// Render evaluates the template with vars (using Go values matching JSON types).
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

// Conversation provides inputs matching transformers' apply_chat_template.
type Conversation struct {
	// Messages contains conversation turns (role, content, tool calls for assistant turns, and call IDs for tool responses).
	Messages []map[string]any
	// Tools contains JSON function schemas available to the model.
	Tools []map[string]any
	// AddGenerationPrompt appends the assistant turn prefix at the end of the prompt.
	AddGenerationPrompt bool
	// Tokens maps special token variable names (such as bos_token and eos_token) to strings.
	Tokens map[string]string
	// Extra supplies additional template variables such as enable_thinking.
	Extra map[string]any
	// Now overrides the timestamp returned by strftime_now (defaults to time.Now when zero).
	Now time.Time
}

// Conversation renders c through the template.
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
