package models

import (
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/models"
	nvidiaconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/nvidia/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

func Register(registry *models.Registry) {
	registry.Register(models.Listing{Provider: nvidiaconfig.Name, Read: Read})
}

// Read takes the facts that only NVIDIA's listing states from one listed item: the model's type, and its tool, structured output and
// thinking support.
func Read(item map[string]any, facts *provider.Facts) {
	model, _ := item["model_type"].(string)
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "llm", "chat":
		facts.Kind = "chat"
	case "vlm":
		facts.Kind = "chat"
		for _, input := range []string{"text", "image"} {
			if !slices.Contains(facts.Inputs, input) {
				facts.Inputs = append(facts.Inputs, input)
			}
		}
	case "embedding", "embeddings":
		facts.Kind = "embedding"
	case "reranker", "rerank", "ranking":
		facts.Kind = "rerank"
	}
	if tools, ok := item["supports_tools"].(bool); ok {
		facts.Tools = provider.TriOf(tools)
	}
	if structured, ok := item["supports_structured_output"].(bool); ok {
		facts.Structured = provider.TriOf(structured)
	}
	if thinking, ok := item["supports_thinking"].(bool); ok {
		facts.Reasoning.Known, facts.Reasoning.Takes = true, thinking
	}
}
