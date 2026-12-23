package models

import (
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/models"
	nvidiaconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/nvidia/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

func Register(registry *models.Registry) {
	registry.Register(models.Listing{Provider: nvidiaconfig.Name, Read: Read})
}

// Read extracts model type, tool support, structured output support, and thinking support from an NVIDIA model entry.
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
