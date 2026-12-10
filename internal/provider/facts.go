package provider

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"
)

// Tri is a fact that is true, false, or unknown because no source states it.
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

// Or returns t when a source stated it, otherwise the fallback.
func (t Tri) Or(fallback bool) bool {
	if t == Unknown {
		return fallback
	}
	return t == Yes
}

// Reasoning holds the reasoning facts that a source states for a model. Known is false when no source states any.
type Reasoning struct {
	Known bool `json:"known,omitempty"`
	// Takes reports whether the model accepts reasoning fields.
	Takes bool `json:"takes,omitempty"`
	// Mandatory reports whether the provider refuses a request that turns reasoning off.
	Mandatory bool `json:"mandatory,omitempty"`
	// Toggle reports whether the source lists an on and off switch for reasoning.
	Toggle bool `json:"toggle,omitempty"`
	// Budget reports whether the model accepts a reasoning budget in tokens.
	Budget bool `json:"budget,omitempty"`
	// Efforts lists the effort names the source gives, weakest first when the source orders them.
	Efforts []string `json:"efforts,omitempty"`
	// Default is the effort the provider uses when a request does not ask for one.
	Default string `json:"default,omitempty"`
	// Carrier is the reply field that holds the model's reasoning text.
	Carrier string `json:"carrier,omitempty"`
}

// Mode is a speed or service tier that a source lists for a model: the request fields and headers that ask for it, and its price.
type Mode struct {
	Body    map[string]any    `json:"body,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Price   *Price            `json:"price,omitempty"`
}

// Facts holds everything known at run time about one model on one route. A field is empty until a source states it: the profile's
// overrides, the provider's own listing, the provider's replies and refusals, the models.dev registry, or a probe of a local server.
type Facts struct {
	ID    string `json:"id"`
	Title string `json:"title,omitempty"`
	// Kind is the model's output as the source names it: chat, embedding, image, video, speech, transcription or rerank.
	Kind string `json:"kind,omitempty"`
	// Vendor is the model's maker as the source names it.
	Vendor string `json:"vendor,omitempty"`
	// Canonical is the id that the maker uses for the model, when the listing gives it under another id.
	Canonical string `json:"canonical,omitempty"`
	// Repo is the model's Hugging Face repository.
	Repo string `json:"repo,omitempty"`

	// Window, MaxInput and MaxOutput are sizes in tokens.
	Window    int `json:"window,omitempty"`
	MaxInput  int `json:"max_input,omitempty"`
	MaxOutput int `json:"max_output,omitempty"`
	// MinOutput is the least output cap in tokens that the provider takes for the model.
	MinOutput int `json:"min_output,omitempty"`
	// Largest is the window that the provider accepts on request when it is above Window.
	Largest int `json:"largest,omitempty"`
	// Usable is the window share that the provider lets a request fill.
	Usable float64 `json:"usable,omitempty"`
	// CompactAt is the session size in tokens at which the provider wants the session compacted.
	CompactAt int `json:"compact_at,omitempty"`

	Inputs  []string `json:"inputs,omitempty"`
	Outputs []string `json:"outputs,omitempty"`

	Tools       Tri `json:"tools,omitempty"`
	Temperature Tri `json:"temperature,omitempty"`
	Structured  Tri `json:"structured,omitempty"`
	Caching     Tri `json:"caching,omitempty"`
	// DeveloperInstructions reports whether the model takes its instructions as a developer message: at the start of a Responses request's
	// input instead of in the instructions field, and as the role of a chat request's leading system message.
	DeveloperInstructions Tri `json:"developer_instructions,omitempty"`
	// StopCut reports whether the provider ends a reply cut at its output limit with the finish reason stop.
	StopCut Tri `json:"stop_cut,omitempty"`
	// CacheKey reports whether the model takes a prompt cache key.
	CacheKey Tri `json:"cache_key,omitempty"`
	// Compacts reports whether the provider compacts a conversation itself.
	Compacts Tri `json:"compacts,omitempty"`
	// Markers reports whether the model takes cache markers.
	Markers Tri `json:"markers,omitempty"`

	Reasoning Reasoning `json:"reasoning,omitzero"`
	// APIs lists the APIs the provider serves the model over, as its listing names them, the one it prefers first.
	APIs []APIMode `json:"apis,omitempty"`
	// Modes maps a speed or service tier name to its request fields and price.
	Modes map[string]Mode `json:"modes,omitempty"`
	Price *Price          `json:"price,omitempty"`
	// Voices lists the voices of a speech model.
	Voices []string `json:"voices,omitempty"`

	// Rank is the model's place in the provider's own order, 1 first. It is 0 when the provider gives no order.
	Rank   int  `json:"rank,omitempty"`
	Hidden bool `json:"hidden,omitempty"`
	// Gated is true for a model that only the account's own listing offers, such as one the account's plan opens or one the account owns
	// itself. A kept listing the provider has not confirmed since leaves it out of a catalog
	Gated      bool      `json:"gated,omitempty"`
	Deprecated bool      `json:"deprecated,omitempty"`
	Default    bool      `json:"default,omitempty"`
	Released   time.Time `json:"released,omitzero"`

	// Refused maps a request field that the provider refused for the model to the remedy the refusal gave.
	Refused map[string]string `json:"refused,omitempty"`
	// Extra holds listing fields that only the kind's own hooks read.
	Extra map[string]any `json:"extra,omitempty"`
}

// Fill copies into f every fact that f does not state and other does.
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

// fill copies into r every reasoning fact that r does not state and other does.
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

// Chat reports whether the model answers in text. A model with an unstated kind counts as a chat model unless its stated outputs lack text.
func (f Facts) Chat() bool {
	switch strings.ToLower(f.Kind) {
	case "chat", "language", "text", "llm":
		return true
	case "":
		return len(f.Outputs) == 0 || slices.Contains(f.Outputs, "text")
	}
	return false
}

// Takes reports whether a source states that the model accepts the input, such as image or audio.
func (f Facts) Takes(input string) bool {
	return slices.Contains(f.Inputs, input)
}

// StartShare returns the window share at which the provider wants the session compacted. It is 0 when the provider does not state one.
func (f Facts) StartShare() float64 {
	if f.CompactAt <= 0 || f.Window <= 0 || f.CompactAt >= f.Window {
		return 0
	}
	return float64(f.CompactAt) / float64(f.Window)
}

// StartAt returns the window share at which the session's summary starts, given the profile's share: the share at which the provider
// wants the session compacted when it is earlier, since the provider compacts the session itself there, otherwise the profile's.
func (f Facts) StartAt(setting float64) float64 {
	if share := f.StartShare(); share > 0 && (setting <= 0 || share < setting) {
		return share
	}
	return setting
}

// API returns the API a request for the model takes, given the one the provider's settings name (empty for none) and the route's: the one
// the settings name while the provider serves the model over it or no source says, otherwise the first the provider's listing names for
// the model, otherwise the route's. A program on this computer that runs the turns, over the Agent Client Protocol or as the Codex app
// server, answers over its own API whatever the facts say.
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

// APIOfEndpoint returns the API that a path a listing names for a model is, such as /chat/completions or /v1/responses. Empty for a path
// of no API the host sends.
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

// sdkPackages maps an AI SDK package name, which listings and the models.dev registry give for a model, to the API the model is served over.
var sdkPackages = map[string]APIMode{
	"@ai-sdk/anthropic":         ModeAnthropicMessages,
	"@ai-sdk/openai":            ModeCodexResponses,
	"@ai-sdk/openai-compatible": ModeChatCompletions,
	"@ai-sdk/google":            ModeGeminiNative,
}

// APIOfPackage returns the API that a model served through the AI SDK package is sent over. It is empty for a package the host has no API for.
func APIOfPackage(name string) APIMode {
	return sdkPackages[strings.ToLower(strings.TrimSpace(name))]
}

// Clone returns a copy of f that shares no map or slice with it.
func (f Facts) Clone() Facts {
	f.Inputs, f.Outputs, f.Voices, f.APIs = slices.Clone(f.Inputs), slices.Clone(f.Outputs), slices.Clone(f.Voices), slices.Clone(f.APIs)
	f.Reasoning.Efforts = slices.Clone(f.Reasoning.Efforts)
	f.Modes, f.Refused, f.Extra = maps.Clone(f.Modes), maps.Clone(f.Refused), maps.Clone(f.Extra)
	return f
}
