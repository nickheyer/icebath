package provider

import (
	"cmp"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Hosts that take one request format only
var hostModes = map[string]APIMode{"api.x.ai": ModeCodexResponses, "api.meta.ai": ModeCodexResponses, "api.actual.inc": ModeChatCompletions,
	"api.router.com": ModeCodexResponses, "api.anthropic.com": ModeAnthropicMessages}

// Host of an address in lower case, empty when it has none
func Hostname(address string) string {
	parsed, err := url.Parse(strings.TrimSpace(address))
	if err != nil {
		return ""
	}
	return strings.ToLower(parsed.Hostname())
}

// Request format an endpoint's address says it takes: its host's own, the Responses API of OpenAI's, Anthropic messages for an anthropic
// path or Kimi's coding endpoint. Empty when the address says nothing
func ModeForURL(address string) APIMode {
	host := Hostname(address)
	if mode, ok := hostModes[host]; ok {
		return mode
	}
	if host == "api.openai.com" {
		return ModeCodexResponses
	}
	normalized := strings.ToLower(strings.TrimRight(strings.TrimSpace(address), "/"))
	path := ""
	if parsed, err := url.Parse(normalized); err == nil {
		path = parsed.Path
	}
	if strings.HasSuffix(path, "/anthropic") || strings.HasSuffix(path, "/anthropic/v1") || host == "api.kimi.com" && strings.Contains(normalized, "/coding") {
		return ModeAnthropicMessages
	}
	if NativeGemini(address) {
		return ModeGeminiNative
	}
	return ""
}

// Whether the address is Google's own Gemini API, AI Studio's or Vertex AI express mode, rather than an OpenAI compatible surface of it
func NativeGemini(address string) bool {
	normalized := strings.ToLower(strings.TrimRight(strings.TrimSpace(address), "/"))
	if strings.HasSuffix(normalized, "/openai") {
		return false
	}
	return strings.Contains(normalized, "generativelanguage.googleapis.com") ||
		strings.Contains(normalized, "aiplatform.googleapis.com") && !strings.Contains(normalized, "/endpoints/")
}

var versionSegment = regexp.MustCompile(`(?i)^v\d+(?:alpha|beta)?\d*$`)

// Native base of a Gemini address: the OpenAI suffix taken off, a Vertex OpenAI endpoint as its publishers/google path, an express base
// completed to it, the API version added when missing. AI Studio's v1beta for none
func GeminiBase(base string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(base), "/")
	if lower := strings.ToLower(trimmed); strings.Contains(lower, "aiplatform.googleapis.com") {
		if i := strings.Index(lower, "/endpoints/"); i >= 0 {
			trimmed = trimmed[:i] + "/publishers/google"
		}
	}
	if strings.HasSuffix(strings.ToLower(trimmed), "/openai") {
		trimmed = strings.TrimRight(trimmed[:len(trimmed)-len("/openai")], "/")
	}
	if trimmed == "" {
		trimmed = "https://generativelanguage.googleapis.com/v1beta"
	}
	last := trimmed[strings.LastIndex(trimmed, "/")+1:]
	lower := strings.ToLower(trimmed)
	if strings.Contains(lower, "aiplatform.googleapis.com") {
		if strings.HasSuffix(lower, "/publishers/google") {
			return trimmed
		}
		if !strings.Contains(lower, "/projects/") && !versionSegment.MatchString(last) {
			trimmed += "/v1beta1"
		}
		return trimmed + "/publishers/google"
	}
	if versionSegment.MatchString(last) {
		return trimmed
	}
	return trimmed + "/v1beta"
}

// Request formats a setting may name
func KnownMode(mode string) bool {
	switch APIMode(mode) {
	case ModeChatCompletions, ModeAnthropicMessages, ModeCodexResponses, ModeGeminiNative, ModeBedrockConverse, ModeCodexAppServer:
		return true
	}
	return false
}

// Speed tiers a request can ask for, as their words and the tiers they stand for: normal is none
var (
	normalTiers = map[string]bool{"": true, "normal": true, "default": true, "standard": true, "off": true, "none": true}
	tierWords   = map[string]string{"fast": "priority", "priority": "priority", "on": "priority", "ultrafast": "ultrafast", "ultra": "ultrafast",
		"auto": "auto", "cold": "cold", "slow": "flex", "flex": "flex"}
	// staticTiers lists the tiers that a request asks for directly, without their own window.
	staticTiers = map[string]bool{"priority": true, "ultrafast": true, "flex": true}
	// Tiers that ask for the fast one for a while: after each message a user sends, and on a session's first reply alone
	boundedTiers = map[string]bool{"auto": true, "cold": true}
)

// Tier a word asks for, empty for the normal tier. An error for a word that names none
func Tier(word string) (string, error) {
	word = strings.ToLower(strings.TrimSpace(word))
	if normalTiers[word] {
		return "", nil
	}
	tier, ok := tierWords[word]
	if !ok {
		return "", &unknownTier{word}
	}
	return tier, nil
}

type unknownTier struct{ word string }

func (e *unknownTier) Error() string { return "There is no service tier named " + e.word + "." }

// Whether the tier is one a single request asks for: priority, ultrafast or flex
func StaticTier(tier string) bool { return staticTiers[tier] }

// Whether the tier asks for the fast one for a while rather than with every request, auto or cold
func BoundedTier(tier string) bool { return boundedTiers[tier] }

// Word a tier is shown by
func TierWord(tier string) string {
	switch tier {
	case "priority":
		return "fast"
	case "flex":
		return "slow"
	case "":
		return "normal"
	}
	return tier
}

// Models of OpenAI's own API that take no flex tier, as its flex processing guide says: "Flex is unavailable on GPT-6.2 Astra and GPT-6.2
// Sol, and we won't be adding it to future models." (https://developers.openai.com/api/docs/guides/flex-processing, fetched Dec 1, 2026)
var flexless = []string{"gpt-6.2-astra", "gpt-6.2-sol"}

// Request fields that ask for the slower, cheaper tier on the route, nil where the vendor offers none for the model or the tree does not
// know its value for it: OpenAI's own API, service_tier flex, for its GPT and o models but those it names as having none
func SlowFields(model, kind, base string) map[string]any {
	if !fastOpenAIModel(model) || slices.Contains(flexless, strings.TrimSuffix(bareModel(model), "-900k")) {
		return nil
	}
	if kind != "" && kind != "openai" && kind != "openai-api" {
		return nil
	}
	if host := Hostname(base); host != "" && host != "api.openai.com" {
		return nil
	}
	return map[string]any{"service_tier": "flex"}
}

// Request fields that ask for the tier on the route, the slower one included, nil where the model there has no such tier: the rows of the
// vendors that sell a model's tiers on their own platforms (Google's Gemini API, Amazon Bedrock, Microsoft Foundry, Claude on Vertex AI),
// then those of the first party APIs of OpenAI, Anthropic and xAI
func TierFields(model, kind, base, tier string) map[string]any {
	if !staticTiers[tier] {
		return nil
	}
	if platform := platformOf(kind, base); platform != "" {
		return platformFields(platform, model, tier)
	}
	if tier == "flex" {
		return SlowFields(model, kind, base)
	}
	return FastFields(model, kind, base, tier)
}

// Platforms with tier rows of their own
const (
	platformGemini  = "gemini"
	platformBedrock = "bedrock"
	platformAzure   = "azure-foundry"
	platformVertex  = "vertex"
)

// Platform of the route whose tiers its own row says, empty for any other: the kind names it, otherwise the host of its address does.
// Gemini's API is its native one alone, the one its flex and priority guides document. Its OpenAI compatible surface takes no tier
func platformOf(kind, base string) string {
	host := Hostname(base)
	switch kind = strings.ToLower(strings.TrimSpace(kind)); {
	case kind == platformGemini || kind == "" && host == "generativelanguage.googleapis.com":
		if base == "" || NativeGemini(base) && host == "generativelanguage.googleapis.com" {
			return platformGemini
		}
	case kind == platformBedrock || kind == "" && strings.HasPrefix(host, "bedrock-runtime.") && strings.HasSuffix(host, ".amazonaws.com"):
		return platformBedrock
	case kind == platformAzure || kind == "" && (strings.HasSuffix(host, ".openai.azure.com") || strings.HasSuffix(host, ".services.ai.azure.com")):
		return platformAzure
	case kind == platformVertex || kind == "" && strings.HasSuffix(host, "aiplatform.googleapis.com"):
		return platformVertex
	}
	return ""
}

var (
	// Gemini models the Gemini API serves at the flex and at the priority tier, both guides listing the same ones: "Gemini 4 Carbon", "Gemini 4
	// Argon", ..., "Gemini 2.5 Flash-Lite" (aistudio.google.com/docs/flex-inference?generate-content=true and
	// /docs/priority-inference?generate-content=true), by their ids on aistudio.google.com/docs/models. Fetched Dec 1, 2026
	geminiTiered = map[string]bool{"gemini-4-carbon": true, "gemini-4-argon": true, "gemini-4-neon": true, "gemini-4-hydrogen": true,
		"gemini-3.8-flash": true, "gemini-3.6-flash": true, "gemini-3.5-flash-lite": true, "gemini-3.1-flash-lite": true,
		"gemini-3.1-pro-preview": true, "gemini-3-flash-preview": true, "gemini-3-pro-image": true, "gemini-2.5-flash-image": true,
		"gemini-2.5-flash-lite": true}
	// OpenAI models Microsoft Foundry serves at each tier a request asks: priority processing's "Latency target" table
	// (learn.microsoft.com/en-us/azure/foundry/openai/concepts/priority-processing) and flex processing's "Review supported models" table
	// (learn.microsoft.com/en-us/azure/foundry/openai/how-to/flex-processing), fetched Dec 1, 2026. A deployment is called by its name,
	// which these are matched by
	azureTiered = map[string]map[string]bool{
		"priority": {"gpt-6-sol": true, "gpt-5.6-terra": true, "gpt-5.6-sol": true, "gpt-5.5": true, "gpt-5.4-mini": true, "gpt-5.4": true,
			"gpt-5.2": true, "gpt-5.1": true, "gpt-4.1": true},
		"flex": {"gpt-6.1-sol": true, "gpt-6-sol": true, "gpt-6-luna": true, "gpt-6-astra": true, "gpt-5.6-sol": true, "gpt-5.6-luna": true,
			"gpt-5.6-terra": true},
	}
	// Claude models fast on Microsoft Foundry, from deployments of models of their own: "On Microsoft Foundry, fast mode has its own model
	// IDs, which end in `-fast`. Send requests to a deployment of the fast mode model, and leave out `speed`". And those fast on Claude
	// Models on Google Cloud (Google managed), Vertex AI's, with speed fast (platform.claude.com/docs/en/build-with-claude/fast-mode,
	// fetched Dec 1, 2026)
	foundryFast = map[string]bool{"claude-fable-5-2": true, "claude-mythos-5-2": true, "claude-opus-5-5": true}
	vertexFast  = map[string]bool{"claude-fable-5-2": true, "claude-mythos-5-2": true}
)

// Request fields of the tier on a platform with a row of its own, nil where the model there has none:
//   - Gemini's API: service_tier flex or priority at the top of the body, for the models its guides list;
//   - Bedrock: serviceTier {"type": flex or priority} of the Converse API, for every model but Claude, whose prices name neither tier;
//     a model without the tier is refused or served at the standard one, which the answer's serviceTier says;
//   - Microsoft Foundry: service_tier flex or priority for the OpenAI models its pages list, and for Claude the fast deployment in place
//     of the usual one;
//   - Vertex AI: speed fast for the Claude models Google's platform serves fast.
//
// None has ultrafast, which is OpenAI's own
func platformFields(platform, model, tier string) map[string]any {
	name := strings.TrimSuffix(dateSuffix.ReplaceAllString(dottedNumber.ReplaceAllString(bareModel(model), "$1-$2"), ""), "-fast")
	switch {
	case tier == "ultrafast":
		return nil
	case platform == platformGemini && geminiTiered[bareModel(model)]:
		return map[string]any{"service_tier": tier}
	case platform == platformBedrock && !bedrockClaude(model):
		return map[string]any{"serviceTier": map[string]any{"type": tier}}
	case platform == platformAzure && azureTiered[tier][bareModel(model)]:
		return map[string]any{"service_tier": tier}
	case platform == platformAzure && tier == "priority" && foundryFast[name]:
		return map[string]any{"model": name + "-fast"}
	case platform == platformVertex && tier == "priority" && vertexFast[name]:
		return map[string]any{"speed": "fast"}
	}
	return nil
}

// Where the speed a place asks for (its Speed setting, by its word) has no tier on the route its requests take, which then go at the usual
// tier: the provider and the model the place names, otherwise the main ones of the profile, as Primary names their settings. The model and
// the provider's title for what is said of it. false for normal speed, a speed that asks for no tier with every request, or a route that
// can't be told from the settings
func (r *Registry) Untiered(cfg *config.Config, name, model, word string) (string, string, bool) {
	tier, err := Tier(word)
	if err != nil || !StaticTier(tier) {
		return "", "", false
	}
	name, model = strings.TrimSpace(name), strings.TrimSpace(model)
	if providerKey, modelKey, ok := r.Primary(); ok && name == "" {
		name = strings.TrimSpace(cfg.GetString(providerKey))
		model = cmp.Or(model, strings.TrimSpace(cfg.GetString(modelKey)))
	}
	instance, ok := r.Instance(cfg, name)
	if !ok {
		return "", "", false
	}
	model = cmp.Or(model, instance.Spec.DefaultModel)
	if model == "" || len(TierFields(model, instance.Spec.Name, instance.Spec.BaseURL, tier)) > 0 {
		return "", "", false
	}
	return model, cmp.Or(instance.Spec.DisplayName, instance.ID), true
}

// Fields of a request that name a tier, in every shape TierFields writes them. Model only where it names a fast deployment
var tierKeys = []string{"service_tier", "speed", "serviceTier"}

// Whether the request fields name a tier themselves, any tier, normal included
func NamesTier(extra map[string]any) bool {
	for _, key := range tierKeys {
		if _, ok := extra[key]; ok {
			return true
		}
	}
	return FastDeployment(extra)
}

// Tier the request fields ask for, by its name, in every shape TierFields writes: priority for the faster one (Priority Processing, fast
// mode, a fast deployment), flex, ultrafast. Empty for none
func AskedTier(extra map[string]any) string {
	if speed, _ := extra["speed"].(string); speed == "fast" || FastDeployment(extra) {
		return "priority"
	}
	if tier, _ := extra["service_tier"].(string); staticTiers[tier] {
		return tier
	}
	if shape, _ := extra["serviceTier"].(map[string]any); shape != nil {
		if tier, _ := shape["type"].(string); staticTiers[tier] {
			return tier
		}
	}
	return ""
}

// The request fields with every field that names a tier taken out, so they ask for the usual one
func WithoutTier(extra map[string]any) map[string]any {
	out := maps.Clone(extra)
	if FastDeployment(out) {
		delete(out, "model")
	}
	for _, key := range tierKeys {
		delete(out, key)
	}
	return out
}

// Whether the fields send the request to the fast deployment of a Claude model, as Microsoft Foundry serves fast mode
func FastDeployment(extra map[string]any) bool {
	model, _ := extra["model"].(string)
	name := dateSuffix.ReplaceAllString(dottedNumber.ReplaceAllString(bareModel(model), "$1-$2"), "")
	return strings.HasSuffix(name, "-fast") && foundryFast[strings.TrimSuffix(name, "-fast")]
}

// Whether a Bedrock model id names a Claude model, with or without the prefix of its inference profile
func bedrockClaude(model string) bool {
	id := strings.ToLower(strings.TrimSpace(model))
	id = id[strings.LastIndex(id, "/")+1:]
	return strings.HasPrefix(id, "anthropic.") || strings.Contains(id, ".anthropic.")
}

var (
	// OpenAI flagships Priority Processing serves, and the models it serves Ultrafast for
	fastOpenAI     = []string{"gpt-", "o1", "o3", "o4"}
	ultrafastSlugs = map[string]bool{"gpt-6-astra": true, "gpt-6.1-sol": true}
	// Claude models that take the fast speed: "Fast mode is available on Claude Fable 5.2, Claude Mythos 5.2, and Claude Opus 5.5. Fast mode
	// is in research preview on Claude Opus 5." (platform.claude.com/docs/en/build-with-claude/fast-mode, fetched Dec 1, 2026)
	fastClaude   = map[string]bool{"claude-fable-5-2": true, "claude-mythos-5-2": true, "claude-opus-5": true, "claude-opus-5-5": true}
	dottedNumber = regexp.MustCompile(`(\d)\.(\d)`)
	dateSuffix   = regexp.MustCompile(`-\d{8}$`)
)

// Model id without its vendor and variant parts, in lower case
func bareModel(model string) string {
	name := strings.ToLower(strings.TrimSpace(model))
	name, _, _ = strings.Cut(name, ":")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	return name
}

func fastClaudeModel(model string) bool {
	return fastClaude[dateSuffix.ReplaceAllString(dottedNumber.ReplaceAllString(bareModel(model), "$1-$2"), "")]
}

// Whether the model is of the Grok 4.6 family
func Grok46(model string) bool {
	name := strings.ReplaceAll(bareModel(model), "_", "-")
	return name == "grok-4.6" || strings.HasPrefix(name, "grok-4.6-")
}

func fastOpenAIModel(model string) bool {
	base := bareModel(model)
	if base == "" || strings.Contains(base, "codex") {
		return false
	}
	for _, prefix := range fastOpenAI {
		if strings.HasPrefix(base, prefix) {
			return true
		}
	}
	return false
}

// Request fields that ask for the tier on the route, nil when the model or the provider that bills for it does not offer it: only the
// first party endpoint of a model's maker may be sent them
func FastFields(model, kind, base, tier string) map[string]any {
	claude, grok := fastClaudeModel(model), Grok46(model)
	if !claude && !grok && !fastOpenAIModel(model) {
		return nil
	}
	allowed := map[string]string{"openai": "api.openai.com", "openai-api": "api.openai.com", "openai-codex": "chatgpt.com"}
	switch {
	case claude:
		allowed = map[string]string{"anthropic": "api.anthropic.com"}
	case grok:
		allowed = map[string]string{"xai": "api.x.ai"}
	}
	if kind != "" {
		if _, ok := allowed[strings.ToLower(kind)]; !ok {
			return nil
		}
	}
	if host := Hostname(base); host != "" {
		found := false
		for _, h := range allowed {
			found = found || h == host
		}
		if !found {
			return nil
		}
	}
	switch {
	case tier == "ultrafast" && ultrafastSlugs[strings.TrimSuffix(bareModel(model), "-900k")]:
		return map[string]any{"service_tier": "ultrafast"}
	case tier == "ultrafast":
		return nil
	case claude:
		return map[string]any{"speed": "fast"}
	}
	return map[string]any{"service_tier": "priority"}
}

// Whether the address is OpenAI's own Codex backend rather than a proxy of it
func OfficialCodex(base string) bool {
	parsed, err := url.Parse(strings.TrimSpace(base))
	if err != nil || parsed.Scheme != "https" || !strings.EqualFold(parsed.Hostname(), "chatgpt.com") || parsed.Port() != "" && parsed.Port() != "443" {
		return false
	}
	path := strings.TrimRight(parsed.Path, "/")
	return path == "/backend-api/codex" || strings.HasPrefix(path, "/backend-api/codex/")
}
