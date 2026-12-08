package provider

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	llamacppconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type specs struct {
	engine *engine.Engine
}

func Register(registry *provider.Registry, e *engine.Engine) {
	registry.Register(&specs{engine: e})
}

// The local models: llama.cpp's server icebath runs on this computer, or one a user runs at an address of their own. Chat completions
// with no key of a user's, each model's window and abilities listed by the plugin's models.Lister from its file
func (s *specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:               llamacppconfig.Name,
		DisplayName:        llamacppconfig.Title,
		Description:        "Run by icebath with llama.cpp",
		BaseURL:            fmt.Sprintf("http://127.0.0.1:%d/v1", llamacppconfig.DefaultPort),
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthNone,
		Aliases:            []string{"llama.cpp", "llama-cpp"},
		Local:              true,
		VisionToolMessages: true,
		Carriers:           []string{"reasoning_content"},
		Shape:              shape,
		Prepare:            s.engine.Prepare,
		RejectionHint:      hint,
	}}
}

// effortField is where llama.cpp hands a chat template the effort asked for, and where a refusal of it is kept.
const effortField = "chat_template_kwargs.reasoning_effort"

// shape returns thinking as the model's chat template takes it, through the values llama.cpp hands the template: its switch of thinking,
// on unless the session turns it off, where the template has one or what it takes is unknown, and the effort asked for held to the
// efforts the template takes, the least of them when thinking is off and the template can't turn it off. It returns nothing for a session
// that asks nothing, or a model that does not think.
func shape(call *provider.Call) (map[string]any, map[string]any) {
	reasoning := call.Facts.Reasoning
	if !call.Ask.Set || reasoning.Known && !reasoning.Takes {
		return nil, nil
	}
	values := map[string]any{}
	if !reasoning.Known || reasoning.Toggle {
		values["enable_thinking"] = !call.Ask.Off
	}
	if efforts := call.Facts.EffortsFor(effortField); len(efforts) > 0 && call.Facts.Sends(effortField) {
		switch effort := call.Ask.Clamped(efforts).Effort; {
		case call.Ask.Off && !slices.Contains(efforts, "none"):
			values["reasoning_effort"] = efforts[0]
		case call.Ask.Off:
			values["reasoning_effort"] = "none"
		case effort != "" && slices.Contains(efforts, effort):
			values["reasoning_effort"] = effort
		}
	}
	if len(values) == 0 {
		return nil, nil
	}
	return nil, map[string]any{"chat_template_kwargs": values}
}

// What a refusal of a llama.cpp server means and what to do about it, beside its own words
func hint(status int, _, message string) []string {
	text := strings.ToLower(message)
	switch {
	case strings.Contains(text, "exceeds the available context size") || strings.Contains(text, "exceed_context_size"):
		return []string{"The session no longer fits the local model's context window. Type /compress to shorten it, or raise Context " +
			"size in /llamacpp if this computer has the memory."}
	case status == http.StatusServiceUnavailable || strings.Contains(text, "loading model"):
		return []string{"The local model is still loading into memory. Send your message again in a moment."}
	case strings.Contains(text, "model") && strings.Contains(text, "not found"):
		return []string{"The local server does not have that model. Pick a model in /llamacpp."}
	case strings.Contains(text, "error parsing grammar") || strings.Contains(text, "json-schema-to-grammar") ||
		strings.Contains(text, "unable to generate parser"):
		return []string{"The local model's chat template can't handle the tool arguments. Pick another model in /llamacpp, or download a " +
			"newer build of this model."}
	case strings.Contains(text, "failed to load") || strings.Contains(text, "out of memory") || strings.Contains(text, "unable to allocate"):
		return []string{"The local model did not fit in memory. Close programs that use the GPU, pick a smaller model in /llamacpp, or set " +
			"a smaller Context size there."}
	}
	return nil
}
