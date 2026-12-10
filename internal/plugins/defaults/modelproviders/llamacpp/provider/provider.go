package provider

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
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

// The local models: the llama.cpp server icebath runs on this computer, or a server a user runs at an address they choose. Chat
// completions work without the user's key, and the plugin's models.Lister lists each model's window and abilities from its file
func (s *specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:               llamacppconfig.Name,
		Rank:               8,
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
		ProgressStream:     true,
		TemplateCount:      true,
		ImageTypes:         []string{"image/png", "image/jpeg"},
		Evicts:             s.evicts,
	}}
}

// evicts returns the model idle timeout of the server icebath runs plus two sweeps of its supervisor, zero for a server a user runs
func (s *specs) evicts(_ *config.Config, route provider.Route) time.Duration {
	if !s.engine.Managed(route.BaseURL) {
		return 0
	}
	unload := s.engine.IdleUnload()
	if unload <= 0 {
		return 0
	}
	return unload + 2*engine.SweepEvery
}

// effortField is the field where llama.cpp gives a chat template the requested effort, and where a refusal to take that effort is kept.
const effortField = "chat_template_kwargs.reasoning_effort"

// shape returns thinking in the form the model's chat template takes, through the values llama.cpp gives the template. The thinking
// switch is on unless the session turns it off, where the template has a switch or its inputs are unknown. The requested effort is kept
// within the efforts the template takes, and is the least effort when thinking is off and the template can't turn it off. It returns
// nothing when the session asks nothing, or when the model does not think.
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

// Explains a llama.cpp server's refusal and what to do about it, beside the server's message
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
