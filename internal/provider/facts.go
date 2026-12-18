package provider

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

// Tri represents a three-state boolean fact: Unknown, Yes, or No.
type Tri int8

const (
	Unknown Tri = iota
	Yes
	No
)

// TriOf returns Yes for true and No for false.
func TriOf(stated bool) Tri {
	if stated {
		return Yes
	}
	return No
}

// Or returns true if t is Yes, false if t is No, or fallback if t is Unknown.
func (t Tri) Or(fallback bool) bool {
	if t == Unknown {
		return fallback
	}
	return t == Yes
}

// Reasoning describes a model's reasoning capabilities. Known is false when no source provides reasoning metadata.
type Reasoning struct {
	Known bool `json:"known,omitempty"`
	// Takes reports whether the model accepts reasoning fields.
	Takes bool `json:"takes,omitempty"`
	// Mandatory reports whether the provider rejects requests that disable reasoning.
	Mandatory bool `json:"mandatory,omitempty"`
	// Toggle reports whether the source lists an on/off switch for reasoning.
	Toggle bool `json:"toggle,omitempty"`
	// Budget reports whether the model accepts a reasoning token budget.
	Budget bool `json:"budget,omitempty"`
	// Efforts lists supported effort levels, weakest first when ordered by the source.
	Efforts []string `json:"efforts,omitempty"`
	// Default is the effort used when a request omits one.
	Default string `json:"default,omitempty"`
	// Carrier is the response field containing reasoning text.
	Carrier string `json:"carrier,omitempty"`
}

// Mode describes a speed or service tier for a model, including its request fields, headers, and price.
type Mode struct {
	Body    map[string]any    `json:"body,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Price   *Price            `json:"price,omitempty"`
}

// Facts aggregates known metadata for one model on one route from overrides, provider listings, refusals, models.dev, and local probes.
type Facts struct {
	ID    string `json:"id"`
	Title string `json:"title,omitempty"`
	// Kind is the model modality (chat, embedding, image, video, speech, transcription, or rerank).
	Kind string `json:"kind,omitempty"`
	// Vendor is the model creator.
	Vendor string `json:"vendor,omitempty"`
	// Canonical is the creator's canonical model ID when a listing uses an alias.
	Canonical string `json:"canonical,omitempty"`
	// Repo is the model's Hugging Face repository.
	Repo string `json:"repo,omitempty"`
	// About is a short description from the provider's listing or a configured model catalog.
	About string `json:"about,omitempty"`

	// Window, MaxInput, and MaxOutput are token limits.
	Window    int `json:"window,omitempty"`
	MaxInput  int `json:"max_input,omitempty"`
	MaxOutput int `json:"max_output,omitempty"`
	// MinOutput is the minimum output token cap accepted by the provider.
	MinOutput int `json:"min_output,omitempty"`
	// Largest is the extended context window accepted on request when larger than Window.
	Largest int `json:"largest,omitempty"`
	// Usable is the fraction of the context window that requests may fill.
	Usable float64 `json:"usable,omitempty"`
	// CompactAt is the token threshold at which the provider requests session compaction.
	CompactAt int `json:"compact_at,omitempty"`

	Inputs  []string `json:"inputs,omitempty"`
	Outputs []string `json:"outputs,omitempty"`

	Tools       Tri `json:"tools,omitempty"`
	Temperature Tri `json:"temperature,omitempty"`
	Structured  Tri `json:"structured,omitempty"`
	Caching     Tri `json:"caching,omitempty"`
	// DeveloperInstructions reports whether the model accepts instructions as a developer message rather than in the instructions or leading system field.
	DeveloperInstructions Tri `json:"developer_instructions,omitempty"`
	// StopCut reports whether the provider ends truncated replies with finish reason stop.
	StopCut Tri `json:"stop_cut,omitempty"`
	// CacheKey reports whether the model accepts a prompt cache key.
	CacheKey Tri `json:"cache_key,omitempty"`
	// Compacts reports whether the provider compacts conversations server-side.
	Compacts Tri `json:"compacts,omitempty"`
	// Markers reports whether the model accepts cache markers.
	Markers Tri `json:"markers,omitempty"`
	// StreamToolArgs reports whether the model accepts progressive function-call argument streaming.
	StreamToolArgs Tri `json:"stream_tool_args,omitempty"`

	Reasoning Reasoning `json:"reasoning,omitzero"`
	// APIs lists supported API modes in preference order.
	APIs []APIMode `json:"apis,omitempty"`
	// Modes maps speed or service tier names to request fields and pricing.
	Modes map[string]Mode `json:"modes,omitempty"`
	Price *Price          `json:"price,omitempty"`
	// Voices lists available voices for a speech model.
	Voices []string `json:"voices,omitempty"`

	// Rank is the model's 1-based position in the provider's ordering, or 0 if unranked.
	Rank   int  `json:"rank,omitempty"`
	Hidden bool `json:"hidden,omitempty"`
	// Gated is true for models returned only in an account-specific listing (such as plan-gated or custom models).
	Gated      bool      `json:"gated,omitempty"`
	Deprecated bool      `json:"deprecated,omitempty"`
	Default    bool      `json:"default,omitempty"`
	Released   time.Time `json:"released,omitzero"`
	// Trains is true when the provider's listing says the vendor may train on prompts and responses sent to the model.
	Trains bool `json:"trains,omitempty"`

	// Refused maps rejected request fields to their learned remedy.
	Refused map[string]string `json:"refused,omitempty"`
	// Extra holds provider-specific listing fields.
	Extra map[string]any `json:"extra,omitempty"`
}

// Fill populates unset fields in f from other.
func (f *Facts) Fill(other Facts) {
	text := func(own *string, stated string) {
		if *own == "" {
			*own = stated
		}
	}
	size := func(own *int, stated int) {
		if *own == 0 {
			*own = stated
		}
	}
	tri := func(own *Tri, stated Tri) {
		if *own == Unknown {
			*own = stated
		}
	}
	text(&f.ID, other.ID)
	text(&f.Title, other.Title)
	text(&f.Kind, other.Kind)
	text(&f.Vendor, other.Vendor)
	text(&f.Canonical, other.Canonical)
	text(&f.Repo, other.Repo)
	text(&f.About, other.About)
	size(&f.Window, other.Window)
	size(&f.MaxInput, other.MaxInput)
	size(&f.MaxOutput, other.MaxOutput)
	size(&f.MinOutput, other.MinOutput)
	size(&f.Largest, other.Largest)
	size(&f.CompactAt, other.CompactAt)
	size(&f.Rank, other.Rank)
	if f.Usable == 0 {
		f.Usable = other.Usable
	}
	if len(f.Inputs) == 0 {
		f.Inputs = other.Inputs
	}
	if len(f.Outputs) == 0 {
		f.Outputs = other.Outputs
	}
	if len(f.Voices) == 0 {
		f.Voices = other.Voices
	}
	if len(f.APIs) == 0 {
		f.APIs = other.APIs
	}
	tri(&f.Tools, other.Tools)
	tri(&f.Temperature, other.Temperature)
	tri(&f.Structured, other.Structured)
	tri(&f.Caching, other.Caching)
	tri(&f.DeveloperInstructions, other.DeveloperInstructions)
	tri(&f.StopCut, other.StopCut)
	tri(&f.CacheKey, other.CacheKey)
	tri(&f.Compacts, other.Compacts)
	tri(&f.Markers, other.Markers)
	tri(&f.StreamToolArgs, other.StreamToolArgs)
	f.Reasoning.fill(other.Reasoning)
	for name, mode := range other.Modes {
		if _, stated := f.Modes[name]; !stated {
			if f.Modes == nil {
				f.Modes = map[string]Mode{}
			}
			f.Modes[name] = mode
		}
	}
	if f.Price == nil {
		f.Price = other.Price
	}
	f.Hidden = f.Hidden || other.Hidden
	f.Gated = f.Gated || other.Gated
	f.Deprecated = f.Deprecated || other.Deprecated
	f.Default = f.Default || other.Default
	f.Trains = f.Trains || other.Trains
	if f.Released.IsZero() {
		f.Released = other.Released
	}
	for field, remedy := range other.Refused {
		if _, stated := f.Refused[field]; !stated {
			if f.Refused == nil {
				f.Refused = map[string]string{}
			}
			f.Refused[field] = remedy
		}
	}
	for key, value := range other.Extra {
		if _, stated := f.Extra[key]; !stated {
			if f.Extra == nil {
				f.Extra = map[string]any{}
			}
			f.Extra[key] = value
		}
	}
}

// fill populates unset reasoning fields in r from other.
func (r *Reasoning) fill(other Reasoning) {
	if !other.Known {
		return
	}
	if !r.Known {
		efforts, lead, carrier := r.Efforts, r.Default, r.Carrier
		*r = other
		if len(efforts) > 0 {
			r.Efforts = efforts
		}
		r.Default, r.Carrier = firstText(lead, r.Default), firstText(carrier, r.Carrier)
		return
	}
	if len(r.Efforts) == 0 {
		r.Efforts = other.Efforts
	}
	r.Default, r.Carrier = firstText(r.Default, other.Default), firstText(r.Carrier, other.Carrier)
}

func firstText(texts ...string) string {
	for _, text := range texts {
		if text != "" {
			return text
		}
	}
	return ""
}

// Chat reports whether the model produces text responses. Unspecified kinds default to chat unless text is absent from Outputs.
func (f Facts) Chat() bool {
	switch strings.ToLower(f.Kind) {
	case "chat", "language", "text", "llm":
		return true
	case "":
		return len(f.Outputs) == 0 || slices.Contains(f.Outputs, "text")
	}
	return false
}

// Takes reports whether the model accepts the given input modality (such as image or audio).
func (f Facts) Takes(input string) bool {
	return slices.Contains(f.Inputs, input)
}

// StartShare returns the context window fraction at which the provider requests compaction, or 0 if unspecified.
func (f Facts) StartShare() float64 {
	if f.CompactAt <= 0 || f.Window <= 0 || f.CompactAt >= f.Window {
		return 0
	}
	return float64(f.CompactAt) / float64(f.Window)
}

// StartAt returns the earlier of the provider's compaction threshold and the profile setting.
func (f Facts) StartAt(setting float64) float64 {
	if share := f.StartShare(); share > 0 && (setting <= 0 || share < setting) {
		return share
	}
	return setting
}

// API selects the APIMode for a model given the configured mode and current route mode. ACP and Codex app-server routes always use their
// configured or current mode.
func (f Facts) API(configured, current APIMode) APIMode {
	switch {
	case current == ModeACP:
		return current
	case current == ModeCodexAppServer || configured == ModeCodexAppServer:
		return cmp.Or(configured, current)
	}
	if configured != "" && (len(f.APIs) == 0 || slices.Contains(f.APIs, configured)) {
		return configured
	}
	if len(f.APIs) > 0 && !slices.Contains(f.APIs, current) {
		return f.APIs[0]
	}
	return current
}

// APIOfEndpoint maps an endpoint path (such as /chat/completions or /v1/responses) to its APIMode, or empty if unsupported.
func APIOfEndpoint(path string) APIMode {
	path = strings.ToLower(strings.TrimRight(strings.TrimSpace(path), "/"))
	switch {
	case strings.HasSuffix(path, "chat/completions"):
		return ModeChatCompletions
	case strings.HasSuffix(path, "responses"):
		return ModeCodexResponses
	case strings.HasSuffix(path, "messages"):
		return ModeAnthropicMessages
	case strings.HasSuffix(path, "generatecontent") || strings.HasSuffix(path, "streamgeneratecontent"):
		return ModeGeminiNative
	case strings.HasSuffix(path, "converse") || strings.HasSuffix(path, "converse-stream"):
		return ModeBedrockConverse
	}
	return ""
}

// sdkPackages maps AI SDK package names to their APIMode.
var sdkPackages = sync.OnceValue(func() map[string]APIMode {
	return map[string]APIMode{
		"@ai-sdk/anthropic":         ModeAnthropicMessages,
		"@ai-sdk/openai":            ModeCodexResponses,
		"@ai-sdk/openai-compatible": ModeChatCompletions,
		"@ai-sdk/google":            ModeGeminiNative,
	}
})

// APIOfPackage returns the APIMode for an AI SDK package name, or empty if unsupported.
func APIOfPackage(name string) APIMode {
	return sdkPackages()[strings.ToLower(strings.TrimSpace(name))]
}

// Clone returns a copy of f that shares no map or slice with it.
func (f Facts) Clone() Facts {
	f.Inputs, f.Outputs, f.Voices, f.APIs = slices.Clone(f.Inputs), slices.Clone(f.Outputs), slices.Clone(f.Voices), slices.Clone(f.APIs)
	f.Reasoning.Efforts = slices.Clone(f.Reasoning.Efforts)
	f.Modes, f.Refused, f.Extra = maps.Clone(f.Modes), maps.Clone(f.Refused), maps.Clone(f.Extra)
	return f
}
