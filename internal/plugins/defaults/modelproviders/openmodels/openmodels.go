// Package openmodels knows where the tokenizers of the models providers serve are published: the repositories of the Hugging Face hub
// the makers of open models keep them in, and the tiktoken encodings of OpenAI's models. Every provider plugin answers the tokenizers
// host through it with the ids its own API writes
package openmodels

import (
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/tokenizers"
	"github.com/nickheyer/icebath/v2/pkg/tokenizers/tiktoken"
)

// A maker of models: the accounts providers write its models under, its account on the hub, and the repositories of its models by
// the start of their names in lower case
type maker struct {
	accounts []string
	hub      string
	families []family
	// open lists the name prefixes of the models the maker publishes on the hub, when it also serves unpublished models. When it is empty,
	// every model name is published
	open []string
	// closed means the maker does not publish tokenizers for its models, so its model names are never tried on the hub
	closed bool
}

// Whether a name of the maker's may be a repository of its account on the hub
func (m maker) published(name string) bool {
	return len(m.open) == 0 || slices.ContainsFunc(m.open, func(start string) bool { return strings.HasPrefix(name, start) })
}

type family struct {
	start string
	repos []string
}

// Each repository was read from the hub's answer about it (api/models/<repo>/revision/main), its tokenizer files there. A start shared
// by models of one family names the repository whose tokenizer.json and chat template the family's models read
var makers = []maker{
	{accounts: []string{"deepseek", "deepseek-ai"}, hub: "deepseek-ai", families: []family{
		{"deepseek-v4.1-flash-1017", []string{"deepseek-ai/DeepSeek-V4.1-Flash-1017"}},
		{"deepseek-v4.1-flash", []string{"deepseek-ai/DeepSeek-V4.1-Flash"}},
		{"deepseek-v4-flash-vision", []string{"deepseek-ai/DeepSeek-V4-Flash-Vision-Exp"}},
		{"deepseek-v4-flash-0731", []string{"deepseek-ai/DeepSeek-V4-Flash-0731"}},
		{"deepseek-v4-flash", []string{"deepseek-ai/DeepSeek-V4-Flash"}},
		{"deepseek-v4-pro-0813", []string{"deepseek-ai/DeepSeek-V4-Pro-0813"}},
		{"deepseek-v4-pro", []string{"deepseek-ai/DeepSeek-V4-Pro"}},
		// DeepSeek's own names for its newest models, which its API answers with the flash model that sees images
		{"deepseek-flash", []string{"deepseek-ai/DeepSeek-V4.1-Flash"}},
		{"deepseek-chat", []string{"deepseek-ai/DeepSeek-V4.1-Flash"}},
		{"deepseek-reasoner", []string{"deepseek-ai/DeepSeek-V4.1-Flash"}},
		{"deepseek-v3.2-speciale", []string{"deepseek-ai/DeepSeek-V3.2-Speciale"}},
		{"deepseek-v3.2-exp", []string{"deepseek-ai/DeepSeek-V3.2-Exp"}},
		{"deepseek-v3.2", []string{"deepseek-ai/DeepSeek-V3.2"}},
		{"deepseek-v3.1-terminus", []string{"deepseek-ai/DeepSeek-V3.1-Terminus"}},
		{"deepseek-v3.1", []string{"deepseek-ai/DeepSeek-V3.1"}},
		{"deepseek-v3-0324", []string{"deepseek-ai/DeepSeek-V3-0324"}},
		{"deepseek-v3", []string{"deepseek-ai/DeepSeek-V3"}},
		{"deepseek-r1-0528", []string{"deepseek-ai/DeepSeek-R1-0528"}},
		{"deepseek-r1", []string{"deepseek-ai/DeepSeek-R1"}},
	}},
	{accounts: []string{"z-ai", "zai", "zai-org", "thudm", "zhipuai"}, hub: "zai-org", families: []family{
		{"glm-5.3-flash", []string{"zai-org/GLM-5.3-Flash"}},
		{"glm-5.3", []string{"zai-org/GLM-5.3"}},
		{"glm-5.2", []string{"zai-org/GLM-5.2"}},
		{"glm-5.1", []string{"zai-org/GLM-5.1"}},
		{"glm-5", []string{"zai-org/GLM-5"}},
		{"glm-4.7-flash", []string{"zai-org/GLM-4.7-Flash"}},
		{"glm-4.7", []string{"zai-org/GLM-4.7"}},
		{"glm-4.6v-flash", []string{"zai-org/GLM-4.6V-Flash"}},
		{"glm-4.6v", []string{"zai-org/GLM-4.6V"}},
		{"glm-4.6", []string{"zai-org/GLM-4.6"}},
		{"glm-4.5v", []string{"zai-org/GLM-4.5V"}},
		{"glm-4.5-air", []string{"zai-org/GLM-4.5-Air"}},
		{"glm-4.5", []string{"zai-org/GLM-4.5"}},
	}},
	// Every Kimi model of K2 and later reads the same tiktoken.model, its sha256 the same in each repository
	{accounts: []string{"moonshotai", "moonshot", "kimi"}, hub: "moonshotai", families: []family{
		{"kimi-k3.1-pro", []string{"moonshotai/Kimi-K3.1-Pro"}},
		{"kimi-k3", []string{"moonshotai/Kimi-K3"}},
		{"kimi-k2.7-code", []string{"moonshotai/Kimi-K2.7-Code"}},
		{"kimi-for-coding", []string{"moonshotai/Kimi-K2.7-Code"}},
		{"kimi-k2.6", []string{"moonshotai/Kimi-K2.6"}},
		{"kimi-k2.5", []string{"moonshotai/Kimi-K2.5"}},
		{"kimi-k2-thinking", []string{"moonshotai/Kimi-K2-Thinking"}},
		{"kimi-k2-turbo", []string{"moonshotai/Kimi-K2-Instruct-0905"}},
		{"kimi-k2-0905", []string{"moonshotai/Kimi-K2-Instruct-0905"}},
		{"kimi-k2-instruct-0905", []string{"moonshotai/Kimi-K2-Instruct-0905"}},
		{"kimi-k2-0711", []string{"moonshotai/Kimi-K2-Instruct"}},
		{"kimi-k2-instruct", []string{"moonshotai/Kimi-K2-Instruct"}},
		{"kimi-k2", []string{"moonshotai/Kimi-K2-Instruct-0905"}},
		{"kimi-linear-48b-a3b", []string{"moonshotai/Kimi-Linear-48B-A3B-Instruct"}},
	}},
	{accounts: []string{"minimax", "minimaxai"}, hub: "MiniMaxAI", families: []family{
		{"minimax-m3.1-flash", []string{"MiniMaxAI/MiniMax-M3.1-Flash"}},
		{"minimax-m3", []string{"MiniMaxAI/MiniMax-M3"}},
		{"minimax-m2.7", []string{"MiniMaxAI/MiniMax-M2.7"}},
		{"minimax-m2.5", []string{"MiniMaxAI/MiniMax-M2.5"}},
		{"minimax-m2.1", []string{"MiniMaxAI/MiniMax-M2.1"}},
		{"minimax-m2", []string{"MiniMaxAI/MiniMax-M2"}},
		{"minimax-m1", []string{"MiniMaxAI/MiniMax-M1-80k"}},
		{"minimax-text-01", []string{"MiniMaxAI/MiniMax-Text-01"}},
	}},
	// Qwen's API models of a version read the tokenizer of the open models of that version: Qwen3.8's shared by its 27B, Flash-Next and
	// 2.4T models, Qwen3.6's and Qwen3.5's alike, Qwen3's by every Qwen3 model; Qwen3.7 has no open model, so it names none
	{accounts: []string{"qwen", "alibaba", "qwen-ai"}, hub: "Qwen", families: []family{
		{"qwen3.8-max", []string{"Qwen/Qwen3.8-2.4T-A95B"}},
		{"qwen3.8-flash", []string{"Qwen/Qwen3.8-Flash-Next"}},
		{"qwen3.8", []string{"Qwen/Qwen3.8-27B"}},
		{"qwen3.6", []string{"Qwen/Qwen3.6-35B-A3B"}},
		{"qwen3.5", []string{"Qwen/Qwen3.5-397B-A17B"}},
		{"qwen3-coder-next", []string{"Qwen/Qwen3-Coder-Next"}},
		{"qwen3-coder", []string{"Qwen/Qwen3-Coder-480B-A35B-Instruct"}},
		{"qwen3-max", []string{"Qwen/Qwen3-235B-A22B-Instruct-2507"}},
		{"qwen3-plus", []string{"Qwen/Qwen3-235B-A22B-Instruct-2507"}},
		{"qwen3-flash", []string{"Qwen/Qwen3-235B-A22B-Instruct-2507"}},
		{"qwen3-235b-a22b-instruct-2507", []string{"Qwen/Qwen3-235B-A22B-Instruct-2507"}},
		{"qwen3-235b-a22b-thinking-2507", []string{"Qwen/Qwen3-235B-A22B-Thinking-2507"}},
		{"qwen3-", []string{"Qwen/Qwen3-235B-A22B"}},
	}},
	{accounts: []string{"xiaomi", "xiaomimimo"}, hub: "XiaomiMiMo", families: []family{
		{"mimo-v2.6-pro", []string{"XiaomiMiMo/MiMo-V2.6-Pro-RL"}},
		{"mimo-v2.6-flash", []string{"XiaomiMiMo/MiMo-V2.6-Flash-RL"}},
		{"mimo-v2.5-pro", []string{"XiaomiMiMo/MiMo-V2.5-Pro"}},
		{"mimo-v2.5", []string{"XiaomiMiMo/MiMo-V2.5"}},
		{"mimo-v2-flash", []string{"XiaomiMiMo/MiMo-V2-Flash"}},
	}},
	// Step 3.5, 3.7 and 5 read one tokenizer.json, each its own chat template
	{accounts: []string{"stepfun", "stepfun-ai"}, hub: "stepfun-ai", families: []family{
		{"step-5-preview", []string{"stepfun-ai/Step-5-Preview"}},
		{"step-3.7-flash", []string{"stepfun-ai/Step-3.7-Flash"}},
		{"step-3.5-flash", []string{"stepfun-ai/Step-3.5-Flash"}},
		{"step3", []string{"stepfun-ai/step3"}},
	}},
	{accounts: []string{"arcee-ai", "arcee"}, hub: "arcee-ai", families: []family{
		{"trinity-large-thinking", []string{"arcee-ai/Trinity-Large-Thinking"}},
		{"trinity-large-preview", []string{"arcee-ai/Trinity-Large-Preview"}},
		{"trinity-mini", []string{"arcee-ai/Trinity-Mini"}},
		{"trinity-nano", []string{"arcee-ai/Trinity-Nano-Preview"}},
	}},
	// Upstage publishes the tokenizer of each model of its API in a repository of its own
	{accounts: []string{"upstage"}, hub: "upstage", families: []family{
		{"solar-pro4", []string{"upstage/solar-pro4-tokenizer"}},
		{"solar-pro3", []string{"upstage/solar-pro3-tokenizer"}},
		{"solar-pro2", []string{"upstage/solar-pro2-tokenizer"}},
		{"solar-pro", []string{"upstage/solar-pro-tokenizer"}},
		{"solar-mini-4.5", []string{"upstage/solar-mini-4-5-tokenizer"}},
		{"solar-mini4", []string{"upstage/solar-mini-4-5-tokenizer"}},
		{"solar-mini", []string{"upstage/solar-1-mini-tokenizer"}},
		{"solar-open2", []string{"upstage/Solar-Open2-250B"}},
		{"solar-open", []string{"upstage/Solar-Open-100B"}},
	}},
	{accounts: []string{"tencent"}, hub: "tencent", families: []family{
		{"hy4-flash", []string{"tencent/Hy4-flash"}},
		{"hy3-preview", []string{"tencent/Hy3-preview"}},
		{"hy3", []string{"tencent/Hy3"}},
	}},
	// Meta's repositories ask for access first, so the same tokenizer from a copy anyone may download follows each
	{accounts: []string{"meta-llama", "meta", "meta-models"}, hub: "meta-llama", open: []string{"llama-", "meta-llama-"}, families: []family{
		{"llama-4-maverick", []string{"meta-llama/Llama-4-Maverick-17B-128E-Instruct", "unsloth/Llama-4-Maverick-17B-128E-Instruct"}},
		{"llama4-maverick", []string{"meta-llama/Llama-4-Maverick-17B-128E-Instruct", "unsloth/Llama-4-Maverick-17B-128E-Instruct"}},
		{"llama-4-scout", []string{"meta-llama/Llama-4-Scout-17B-16E-Instruct", "unsloth/Llama-4-Scout-17B-16E-Instruct"}},
		{"llama4-scout", []string{"meta-llama/Llama-4-Scout-17B-16E-Instruct", "unsloth/Llama-4-Scout-17B-16E-Instruct"}},
		{"llama-3.3-70b", []string{"meta-llama/Llama-3.3-70B-Instruct", "unsloth/Llama-3.3-70B-Instruct"}},
		{"llama3-3-70b", []string{"meta-llama/Llama-3.3-70B-Instruct", "unsloth/Llama-3.3-70B-Instruct"}},
		{"muse-spark-open", []string{"meta-models/Muse-Spark-Open-816B-A42B"}},
		{"muse-glimmer", []string{"meta-models/Muse-Glimmer-30B"}},
	}},
	// Nemotron 3 Super, Ultra and 3.5 Lightning read one tokenizer.json
	{accounts: []string{"nvidia"}, hub: "nvidia", families: []family{
		{"nemotron-3.5-super-vl", []string{"nvidia/NVIDIA-Nemotron-3.5-Super-VL-120B-A12B-BF16"}},
		{"nemotron-3.5-lightning", []string{"nvidia/NVIDIA-Nemotron-3.5-Lightning-30B-A3B-BF16"}},
		{"nemotron-3-super", []string{"nvidia/NVIDIA-Nemotron-3-Super-120B-A12B-BF16"}},
		{"nemotron-3-ultra", []string{"nvidia/NVIDIA-Nemotron-3-Ultra-550B-A55B-BF16"}},
		{"nemotron-3-nano-omni", []string{"nvidia/Nemotron-3-Nano-Omni-30B-A3B-Reasoning-BF16"}},
		{"nemotron-3-nano", []string{"nvidia/NVIDIA-Nemotron-3-Nano-30B-A3B-BF16"}},
	}},
	{accounts: []string{"mistralai", "mistral"}, hub: "mistralai", families: []family{
		{"mistral-large-4", []string{"mistralai/Mistral-Large-4-1T-A52B"}},
		{"mistral-large-3", []string{"mistralai/Mistral-Large-3-675B-Instruct-2512"}},
		{"mistral-medium-3.5", []string{"mistralai/Mistral-Medium-3.5-128B"}},
		{"mistral-small-4", []string{"mistralai/Mistral-Small-4-119B-2603"}},
		{"devstral-2", []string{"mistralai/Devstral-2-123B-Instruct-2512"}},
		{"devstral-small-2", []string{"mistralai/Devstral-Small-2-24B-Instruct-2512"}},
		{"magistral-small", []string{"mistralai/Magistral-Small-2509"}},
	}},
	{accounts: []string{"google"}, hub: "google", open: []string{"gemma-"}, families: []family{
		{"gemma-4-31b", []string{"google/gemma-4-31B-it"}},
		{"gemma-4-26b-a4b", []string{"google/gemma-4-26B-A4B-it"}},
		{"gemma-4-12b", []string{"google/gemma-4-12B-it"}},
	}},
	{accounts: []string{"openai"}, hub: "openai", open: []string{"gpt-oss-"}, families: []family{
		{"gpt-oss-safeguard-120b", []string{"openai/gpt-oss-safeguard-120b"}},
		{"gpt-oss-safeguard-20b", []string{"openai/gpt-oss-safeguard-20b"}},
		{"gpt-oss-120b", []string{"openai/gpt-oss-120b"}},
		{"gpt-oss-20b", []string{"openai/gpt-oss-20b"}},
	}},
	// Makers whose models' tokenizers are not published, and routers' own names for picking a model: what their models read is counted by
	// the provider or estimated
	{accounts: []string{"anthropic"}, closed: true},
	{accounts: []string{"x-ai", "xai"}, closed: true},
	{accounts: []string{"amazon"}, closed: true},
	{accounts: []string{"cohere"}, closed: true},
	{accounts: []string{"writer"}, closed: true},
	{accounts: []string{"perplexity"}, closed: true},
	{accounts: []string{"openrouter"}, closed: true},
	{accounts: []string{"stealth"}, closed: true},
}

// Tags after a colon that name how a provider serves a model rather than which model it is
var servingTags = []string{"free", "cloud", "thinking", "beta", "extended", "nitro", "floor", "online", "exacto", "latest"}

// A name a repository of the hub may have
var repoPart = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// The maker an account names, the closed ones among them
func makerOf(account string) (maker, bool) {
	for _, m := range makers {
		if slices.Contains(m.accounts, account) {
			return m, true
		}
	}
	return maker{}, false
}

// The family of the longest start a name has among a maker's, and whether the name is that start whole
func (m maker) family(name string) (family, bool, bool) {
	best := -1
	for i, f := range m.families {
		if strings.HasPrefix(name, f.start) && (best < 0 || len(f.start) > len(m.families[best].start)) {
			best = i
		}
	}
	if best < 0 {
		return family{}, false, false
	}
	return m.families[best], true, name == m.families[best].start
}

// The account and the name of a model's id in lower case, a tag of how it is served dropped and one of its size kept as part of the name
func split(id string) (string, string) {
	id = strings.ToLower(strings.TrimSpace(id))
	if base, tag, ok := strings.Cut(id, ":"); ok {
		if slices.Contains(servingTags, tag) {
			id = base
		} else {
			id = base + "-" + tag
		}
	}
	account, name, ok := strings.Cut(id, "/")
	if !ok || strings.Contains(name, "/") {
		return "", id[strings.LastIndex(id, "/")+1:]
	}
	return account, name
}

// The tokenizers of a model by its id as a provider writes it, the most exact first: with its maker's account before it or not, in any
// case, with a tag of how it is served after a colon. The repositories of its family, the id itself as a repository of its maker's
// account on the hub where no family has the id whole, and for OpenAI's models the tiktoken encoding they read. None for a model whose
// tokenizer is not published
func Sources(id string) []tokenizers.Source {
	account, name := split(id)
	if name == "" {
		return nil
	}
	var m maker
	known := false
	if account != "" {
		m, known = makerOf(account)
	}
	if !known {
		// The maker whose family has the longest start the name has
		longest := 0
		for _, candidate := range makers {
			if f, ok, _ := candidate.family(name); ok && len(f.start) > longest {
				m, known, longest = candidate, true, len(f.start)
			}
		}
	}
	if known && m.closed {
		return nil
	}
	var out []tokenizers.Source
	add := func(repo string) {
		if !slices.ContainsFunc(out, func(s tokenizers.Source) bool { return strings.EqualFold(s.Repo, repo) }) {
			out = append(out, tokenizers.Source{Repo: repo, Chat: tokenizers.Template})
		}
	}
	f, matched, whole := m.family(name)
	if matched && whole {
		for _, repo := range f.repos {
			add(repo)
		}
	}
	// The id itself as a repository, unless it is one of the family's in another case, which comes under its own name
	family := func(repo string) bool {
		return slices.ContainsFunc(f.repos, func(r string) bool { return strings.EqualFold(r, repo) })
	}
	if repoPart.MatchString(name) {
		switch {
		case known && !whole && m.published(name) && !family(m.hub+"/"+name):
			add(m.hub + "/" + name)
		case !known && account != "" && repoPart.MatchString(account):
			add(account + "/" + name)
		}
	}
	if matched && !whole {
		for _, repo := range f.repos {
			add(repo)
		}
	}
	if (!known || m.hub == "openai") && (account == "" || account == "openai") {
		out = append(out, OpenAI(name)...)
	}
	return out
}

// The tiktoken encoding of an OpenAI model, framed as OpenAI's cookbook counts its chat models. Gpt-oss reads o200k_harmony, its
// conversation framed by the chat template its repository carries, so the encoding counts it as text alone
func OpenAI(model string) []tokenizers.Source {
	_, name := split(model)
	encoding, ok := tiktoken.ForModel(name)
	if !ok {
		return nil
	}
	if encoding == "o200k_harmony" {
		return []tokenizers.Source{{Encoding: encoding, Chat: tokenizers.Plain}}
	}
	return []tokenizers.Source{{Encoding: encoding, Chat: tokenizers.OpenAI}}
}
