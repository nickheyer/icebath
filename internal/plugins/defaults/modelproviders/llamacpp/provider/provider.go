package provider

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	llamacppconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

type specs struct {
	engine *engine.Engine
}

func Register(registry *provider.Registry, e *engine.Engine) {
	registry.Register(&specs{engine: e})
}

// Specs registers the llama.cpp provider supporting icebath's managed server and external servers.
func (s *specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:        llamacppconfig.Name,
		Wording:     wording,
		DisplayName: llamacppconfig.Title,
		Description: "Run by icebath with llama.cpp",
		BaseURL:     fmt.Sprintf("http://127.0.0.1:%d/v1", llamacppconfig.DefaultPort),
		Mode:        provider.ModeChatCompletions,
		Auth:        provider.AuthNone,
		Aliases:     []string{"llama.cpp", "llama-cpp"},
		Local:       true,
		// A custom provider pointed at the managed server's address is served by it, so its image formats and listing apply.
		Claims:             s.engine.Managed,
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

// evicts returns the idle unload timeout plus two supervisor sweep intervals for managed routes, or 0 for external servers.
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

// effortField is the chat template parameter path for reasoning effort.
const effortField = "chat_template_kwargs.reasoning_effort"

// shape maps requested reasoning settings into llama.cpp chat_template_kwargs parameters.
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

// hint returns actionable guidance for common llama.cpp server errors.
func hint(status int, _, message string) []string {
	text := strings.ToLower(message)
	switch {
	case strings.Contains(text, "exceeds the available context size") || strings.Contains(text, "exceed_context_size"):
		return []string{"Session exceeds the model's context window. Run /compress to shorten it, or increase Context size in /settings " +
			"llamacpp."}
	case status == http.StatusServiceUnavailable || strings.Contains(text, "loading model"):
		return []string{"The local model is still loading into memory. Send your message again in a moment."}
	case strings.Contains(text, "model") && strings.Contains(text, "not found"):
		return []string{"Model not found on the local server. Pick a downloaded model from /llamacpp models with /llamacpp use <model>."}
	case strings.Contains(text, "error parsing grammar") || strings.Contains(text, "json-schema-to-grammar") ||
		strings.Contains(text, "unable to generate parser"):
		return []string{"Model chat template failed to parse tool arguments. Pick another model with /llamacpp use <model>, or download a " +
			"newer version with /llamacpp download <repository>."}
	case strings.Contains(text, "failed to load") || strings.Contains(text, "out of memory") || strings.Contains(text, "unable to allocate"):
		return []string{"Model failed to fit in memory. Close other GPU applications, pick a smaller model from /llamacpp catalog, or lower " +
			"Context size in /settings llamacpp."}
	}
	return nil
}

// wording declares the error text llama.cpp's server sends: a prompt over the slot context, and a schema its grammar cannot compile.
var wording = []provider.Wording{{Reason: provider.ReasonContextOverflow, Phrases: []string{"slot context", "n_ctx_slot"}},
	{Reason: provider.ReasonGrammar, Phrases: []string{"error parsing grammar", "json-schema-to-grammar"}}}
