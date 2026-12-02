package provider

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	llamacppconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// How long the rows of the models of the folder are kept before they are read again
const fresh = 3 * time.Second

type specs struct {
	engine *engine.Engine
	mu     sync.Mutex
	at     time.Time
	rows   map[string]map[string]any
	// The rows are being read again behind the lookups that keep getting the ones before
	reading bool
}

func Register(registry *provider.Registry, e *engine.Engine) {
	registry.Register(&specs{engine: e})
}

// The local models: llama.cpp's server icebath runs on this computer, or one a person runs at an address of their own; chat completions
// with no key of a person's, each model's window and abilities read from its file
func (s *specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:               llamacppconfig.Name,
		DisplayName:        llamacppconfig.Title,
		Description:        "Models that run on this computer with llama.cpp, with no key and nothing sent away",
		BaseURL:            fmt.Sprintf("http://127.0.0.1:%d/v1", llamacppconfig.DefaultPort),
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthNone,
		AuthType:           provider.AuthTypeVirtual,
		Aliases:            []string{"llama.cpp", "llama-cpp"},
		Local:              true,
		VisionToolMessages: true,
		ProbeAlways:        true,
		Carriers:           []string{"reasoning_content"},
		Shape:              shape,
		ModelMetadata:      s.metadata(),
		ContextLength:      s.window,
		Prepare:            s.engine.Prepare,
		RejectionHint:      hint,
	}}
}

// What each model of the folder is, shaped as the rows of the models.dev registry, read once and then again behind the lookups as they
// age, since a lookup of a kind is quick and reading them may wait on the engine listing its devices
func (s *specs) metadata() map[string]map[string]any {
	s.mu.Lock()
	rows, stale := s.rows, time.Since(s.at) >= fresh
	if rows != nil && stale && !s.reading {
		s.reading = true
		go func() {
			read := s.read()
			s.mu.Lock()
			s.rows, s.at, s.reading = read, time.Now(), false
			s.mu.Unlock()
		}()
	}
	s.mu.Unlock()
	if rows != nil {
		return rows
	}
	read := s.read()
	s.mu.Lock()
	s.rows, s.at = read, time.Now()
	s.mu.Unlock()
	return read
}

// The rows of the models of the folder: the window each can grow to on this computer, whether its template takes tools and lets it think,
// whether it sees images
func (s *specs) read() map[string]map[string]any {
	out := map[string]map[string]any{}
	b := s.engine.Budget(true)
	for _, model := range s.engine.Models() {
		if model.Problem != "" {
			continue
		}
		input := []any{"text"}
		if model.Facts.Projector {
			input = append(input, "image")
		}
		row := map[string]any{"name": model.ID, "tool_call": model.Facts.Tools, "reasoning": model.Facts.Thinks,
			"attachment": model.Facts.Projector, "open_weights": true, "modalities": map[string]any{"input": input, "output": []any{"text"}},
			"cost": map[string]any{"input": float64(0), "output": float64(0)}}
		if window := s.engine.Reach(model, b); window > 0 {
			row["limit"] = map[string]any{"context": float64(window), "output": float64(window)}
		}
		if model.Facts.Architecture != "" {
			row["family"] = model.Facts.Architecture
		}
		out[model.ID] = row
	}
	return out
}

// Window a model of the server can grow to on this computer, which the server gives it as a session fills the one it has; 0 for a server a
// person runs, whose own answers tell it
func (s *specs) window(model, baseURL string) int {
	if !s.engine.Managed(baseURL) {
		return 0
	}
	found, ok := s.engine.Model(model)
	if !ok || found.Problem != "" {
		return 0
	}
	return s.engine.Reach(found, s.engine.Budget(true))
}

// Thinking as the chat template of the model takes it, through the values llama.cpp hands the template: its switch of thinking, on unless
// the session turns it off, and the effort asked for held to those the template reads, the least of them when thinking is off and the
// template can't turn it off. Nothing for a session that asks nothing, or a model that does not think
func shape(call *provider.Call) (map[string]any, map[string]any) {
	if !call.Ask.Set || call.Thinking.Known && !call.Thinking.Takes {
		return nil, nil
	}
	values := map[string]any{"enable_thinking": !call.Ask.Off}
	if efforts := call.Thinking.Efforts; len(efforts) > 0 {
		switch effort := call.Ask.Clamped(efforts).Effort; {
		case call.Ask.Off:
			values["reasoning_effort"] = efforts[0]
		case effort != "" && slices.Contains(efforts, effort):
			values["reasoning_effort"] = effort
		}
	}
	return nil, map[string]any{"chat_template_kwargs": values}
}

// What a refusal of a llama.cpp server means and what to do about it, beside its own words
func hint(status int, _, message string) []string {
	text := strings.ToLower(message)
	switch {
	case strings.Contains(text, "exceeds the available context size") || strings.Contains(text, "exceed_context_size"):
		return []string{"The session no longer fits the window of the local model. Type /compress to shorten it, or set Context size in " +
			"/local to a larger window where this computer holds one."}
	case status == http.StatusServiceUnavailable || strings.Contains(text, "loading model"):
		return []string{"The local model is still loading into memory. Send your message again in a moment."}
	case strings.Contains(text, "model") && strings.Contains(text, "not found"):
		return []string{"The local server has no such model. Pick one in /local, which lists the models on this computer."}
	case strings.Contains(text, "error parsing grammar") || strings.Contains(text, "json-schema-to-grammar") ||
		strings.Contains(text, "unable to generate parser"):
		return []string{"The template of the local model can't take the shape of the tools' arguments. Pick another model in /local, or " +
			"download a newer build of this one."}
	case strings.Contains(text, "failed to load") || strings.Contains(text, "out of memory") || strings.Contains(text, "unable to allocate"):
		return []string{"The local model did not fit in memory. Close programs that use the graphics, pick a smaller model in /local, or set " +
			"a smaller Context size there."}
	}
	return nil
}
