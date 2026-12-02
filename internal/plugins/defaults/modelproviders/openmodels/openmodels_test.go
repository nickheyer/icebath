package openmodels

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

func names(sources []tokenizers.Source) []string {
	var out []string
	for _, s := range sources {
		out = append(out, s.Name())
	}
	return out
}

func same(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// A model's id is read however a provider writes it: with its maker's account or one of the names routers give the maker, in any case,
// with a tag of how it is served after a colon, or with its size there as Ollama writes it; its family's repository comes first when the
// id is the family's whole, the id itself as a repository of the maker comes first when it only starts with a family's name
func TestSourcesReadEveryWriting(t *testing.T) {
	for id, want := range map[string][]string{
		"glm-5.2":                           {"zai-org/GLM-5.2"},
		"z-ai/glm-5.2:free":                 {"zai-org/GLM-5.2"},
		"zai-org/GLM-5.2":                   {"zai-org/GLM-5.2"},
		"deepseek/deepseek-v4-pro":          {"deepseek-ai/DeepSeek-V4-Pro"},
		"deepseek-ai/DeepSeek-V4-Pro-0813":  {"deepseek-ai/DeepSeek-V4-Pro-0813"},
		"MiniMax-M2.5":                      {"MiniMaxAI/MiniMax-M2.5"},
		"moonshotai/kimi-k2.6":              {"moonshotai/Kimi-K2.6"},
		"kimi-for-coding":                   {"moonshotai/Kimi-K2.7-Code"},
		"qwen3.8-max-0902":                  {"Qwen/qwen3.8-max-0902", "Qwen/Qwen3.8-2.4T-A95B"},
		"Qwen/Qwen3.5-397B-A17B-fast":       {"Qwen/qwen3.5-397b-a17b-fast", "Qwen/Qwen3.5-397B-A17B"},
		"nemotron-3-nano:30b":               {"nvidia/nemotron-3-nano-30b", "nvidia/NVIDIA-Nemotron-3-Nano-30B-A3B-BF16"},
		"meta-llama/Llama-3.3-70B-Instruct": {"meta-llama/Llama-3.3-70B-Instruct", "unsloth/Llama-3.3-70B-Instruct"},
		"upstage/solar-pro4":                {"upstage/solar-pro4-tokenizer"},
		"inclusionai/ling-3.0-flash:free":   {"inclusionai/ling-3.0-flash"},
		"openai/gpt-oss-120b":               {"openai/gpt-oss-120b", "o200k_harmony"},
		"gpt-5.4-mini":                      {"o200k_base"},
		"openai/gpt-4-turbo":                {"cl100k_base"},
		"gpt-3.5-turbo":                     {"cl100k_base"},
	} {
		if got := names(Sources(id)); !same(got, want) {
			t.Errorf("%s names %v, want %v", id, got, want)
		}
	}
}

// Models whose tokenizers their makers do not publish name none, nor try one of their names on the hub
func TestClosedModelsNameNone(t *testing.T) {
	for _, id := range []string{"claude-opus-5", "anthropic/claude-sonnet-5", "x-ai/grok-4.6", "google/gemini-3.6-flash", "gemini-3.6-flash",
		"openai/gpt-6-sol", "meta/muse-spark-1.2", "openrouter/pareto-code", "amazon/nova-pro-v1"} {
		if got := Sources(id); len(got) != 0 {
			t.Errorf("%s names %v", id, names(got))
		}
	}
}

// A hub repository counts a conversation with its chat template, OpenAI's encodings with the cookbook's framing, and o200k_harmony,
// whose conversations its repository's template frames, as text alone
func TestFramings(t *testing.T) {
	for id, want := range map[string]tokenizers.Chat{"glm-5.2": tokenizers.Template, "gpt-4o": tokenizers.OpenAI} {
		if got := Sources(id); len(got) == 0 || got[0].Chat != want {
			t.Errorf("%s frames as %v, want %v", id, got, want)
		}
	}
	if got := OpenAI("gpt-oss-20b"); len(got) != 1 || got[0].Encoding != "o200k_harmony" || got[0].Chat != tokenizers.Plain {
		t.Errorf("gpt-oss-20b reads %v", got)
	}
}
