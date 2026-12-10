package models

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Lister is a registrant that reads the provider's own listing: every model the route's provider lists, with every fact the listing
// states. ok is false when the registrant does not answer for the route.
type Lister interface {
	List(ctx context.Context, env *Env) (rows []provider.Facts, ok bool)
}

// Listing is the Lister for a kind with an OpenAI-style models reply, at URL or at the models path of the route's base URL. A public
// listing is read without the route's key. Read, when set, takes the facts that only this kind's reply states from one listed item.
type Listing struct {
	Provider string
	URL      string
	Public   bool
	Read     func(item map[string]any, facts *provider.Facts)
}

// Kinds returns the Listing's one kind.
func (l Listing) Kinds() []string {
	return []string{l.Provider}
}

// List reads the listing of the route. At the kind's own base URL it is read at URL, without the key when it is public. At any other
// address, a relay, it is read at the models path of that address with the route's key, since the relay serves its own models, and a
// failed read there is asked again the way a server no kind lists is asked, never at the kind's own address.
func (l Listing) List(ctx context.Context, env *Env) ([]provider.Facts, bool) {
	route := env.Route
	registered, known := provider.Spec{}, false
	if env.Host != nil {
		registered, known = env.Host.providers.Spec(l.Provider)
	}
	if known && sameBase(route.BaseURL, registered.BaseURL) {
		if l.Public {
			route.APIKey, route.Token = "", nil
		}
		items, ok := Fetch(ctx, env.Config, route, l.URL)
		if !ok {
			return nil, false
		}
		return Rows(items, l.Read), true
	}
	if items, ok := Fetch(ctx, env.Config, route, ""); ok {
		return Rows(items, l.Read), true
	}
	// A relay that refused the key or could not be reached is not asked again
	if unlisted, noting := ctx.Value(unlistedKey{}).(*Unlisted); env.Host == nil || strings.TrimSpace(route.BaseURL) == "" ||
		noting && unlisted.Refused() {
		return nil, false
	}
	return env.Host.Endpoint(ctx, env.Config, route)
}

// sameBase reports whether two base URLs are one API: the same origin and the same path.
func sameBase(a, b string) bool {
	return httpx.SameBaseOrigin(a, b) && httpx.BasePath(a) == httpx.BasePath(b)
}

// Fetch reads the items of a models reply at the address, or at the models path of the route's base URL, through the profile's network
// settings. It accepts a bare array and an object that has the items under data or models.
func Fetch(ctx context.Context, cfg *config.Config, route provider.Route, modelsURL string) ([]any, bool) {
	target := strings.TrimSpace(modelsURL)
	if target == "" {
		if route.BaseURL == "" {
			return nil, false
		}
		target = strings.TrimRight(route.BaseURL, "/") + "/models"
	}
	data, err := GetJSON(Routed(ctx, cfg, route), cfg, target, 8*time.Second, listingHeaders(route, minted(ctx, route)))
	if err != nil {
		return nil, false
	}
	if items, ok := listedItems(data); ok {
		return items, true
	}
	noted(ctx, func(u *Unlisted) { u.URL, u.Shape = target, true })
	return nil, false
}

// minted returns the key the route sends: its key, or the key its key command prints. A command that fails leaves the request without a
// key, which the provider then refuses in words of its own.
func minted(ctx context.Context, route provider.Route) string {
	if IsOffline(ctx) {
		return ""
	}
	key, err := route.Key(ctx)
	if err != nil {
		log.Debug().Err(err).Str("provider", route.Provider).Msg("A provider's key could not be had for reading its models")
		return ""
	}
	return key
}

// listedItems returns the items of a decoded models reply: a bare array, or the array under data or models.
func listedItems(data any) ([]any, bool) {
	switch reply := data.(type) {
	case []any:
		return reply, true
	case map[string]any:
		for _, key := range []string{"data", "models"} {
			if items, ok := reply[key].([]any); ok {
				return items, true
			}
		}
	}
	return nil, false
}

// Rows returns the facts of every listed item that has an id. read, when set, adds the facts that only one kind's reply states.
func Rows(items []any, read func(item map[string]any, facts *provider.Facts)) []provider.Facts {
	rows := make([]provider.Facts, 0, len(items))
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		facts, ok := Listed(item)
		if !ok {
			continue
		}
		if read != nil {
			read(item, &facts)
		}
		rows = append(rows, facts)
	}
	return rows
}

// ChatIDs returns the ids of the rows that answer in text and are not hidden, in the listing's order.
func ChatIDs(rows []provider.Facts) []string {
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.Chat() && !row.Hidden {
			ids = append(ids, row.ID)
		}
	}
	return ids
}

// Listed returns the facts that one item of a models reply states, under any field name that a provider's listing is known to use. ok is
// false for an item without an id.
func Listed(item map[string]any) (provider.Facts, bool) {
	id := strings.TrimSpace(firstText(item, "id", "slug", "key", "model", "name"))
	id = strings.TrimPrefix(id, "models/")
	if id == "" {
		return provider.Facts{}, false
	}
	facts := provider.Facts{ID: id, Title: firstText(item, "display_name", "displayName", "title"), Vendor: firstText(item, "owned_by", "publisher",
		"organization", "provider_name", "providerName"), Canonical: firstText(item, "canonical_slug", "canonical_model_id"),
		Repo: firstText(item, "hugging_face_id")}
	if name := text(item["name"]); facts.Title == "" && name != "" && strings.TrimPrefix(name, "models/") != id {
		facts.Title = name
	}
	facts.Window, _ = firstInt(item, append([]string{"inputtokenlimit"}, contextKeys...))
	facts.MaxOutput, _ = firstInt(item, append([]string{"outputtokenlimit"}, outputKeys...))
	if limits, ok := item["limit"].(map[string]any); ok {
		facts.Window = cmp.Or(facts.Window, positive(limits["context"]))
		facts.MaxInput = cmp.Or(facts.MaxInput, positive(limits["input"]))
		facts.MaxOutput = cmp.Or(facts.MaxOutput, positive(limits["output"]))
	}
	if largest := positive(item["max_context_window"]); largest > facts.Window {
		facts.Largest = largest
	}
	if share, ok := number(item["effective_context_window_percent"]); ok && share > 0 && share <= 100 {
		facts.Usable = share / 100
	}
	facts.CompactAt = positive(item["auto_compact_token_limit"])
	facts.Price = listedPrice(item)
	architecture, _ := item["architecture"].(map[string]any)
	modalities, _ := item["modalities"].(map[string]any)
	facts.Inputs = lowered(firstList(texts(item["input_modalities"]), texts(architecture["input_modalities"]), texts(modalities["input"])))
	facts.Outputs = lowered(firstList(texts(item["output_modalities"]), texts(architecture["output_modalities"]), texts(modalities["output"])))
	if modality := text(architecture["modality"]); len(facts.Inputs) == 0 && len(facts.Outputs) == 0 && strings.Contains(modality, "->") {
		in, out, _ := strings.Cut(modality, "->")
		facts.Inputs, facts.Outputs = lowered(strings.Split(in, "+")), lowered(strings.Split(out, "+"))
	}
	capabilities, _ := item["capabilities"].(map[string]any)
	facts.Kind = outputKind(cmp.Or(text(item["type"]), text(capabilities["type"]), text(item["task"])), &facts)
	if parameters, stated := item["supported_parameters"].([]any); stated {
		named := lowered(texts(parameters))
		facts.Tools = provider.TriOf(slices.Contains(named, "tools"))
		facts.Temperature = provider.TriOf(slices.Contains(named, "temperature"))
		facts.Structured = provider.TriOf(slices.Contains(named, "structured_outputs") || slices.Contains(named, "response_format"))
		facts.Reasoning.Known = true
		facts.Reasoning.Takes = slices.Contains(named, "reasoning") || slices.Contains(named, "include_reasoning") ||
			slices.Contains(named, "reasoning_effort")
	}
	listedAbilities(item["capabilities"], &facts)
	if methods, stated := item["supportedGenerationMethods"].([]any); stated && facts.Kind == "" {
		switch named := texts(methods); {
		case slices.Contains(named, "generateContent"):
			facts.Kind = "chat"
		case slices.Contains(named, "embedContent"):
			facts.Kind = "embedding"
		}
	}
	listedReasoning(item, &facts.Reasoning)
	if rank, ok := number(item["priority"]); ok && rank > 0 {
		facts.Rank = int(rank)
	}
	visibility := strings.ToLower(strings.TrimSpace(text(item["visibility"])))
	facts.Hidden = visibility == "hide" || visibility == "hidden" || visibility == "none" || config.Truthy(item["hidden"])
	status := strings.ToLower(strings.TrimSpace(cmp.Or(text(item["status"]), text(item["lifecycle"]))))
	facts.Deprecated = status == "deprecated" || status == "legacy" || status == "retired" || item["deprecation"] != nil
	facts.Default = config.Truthy(item["default"]) || config.Truthy(item["is_default"])
	facts.Released = moment(item["created"], item["created_at"], item["release_date"])
	return facts, true
}

// outputKind returns a model's kind in the Facts vocabulary, from the word a listing uses for its type or task. A word that only says the
// item is a model, or a word no known listing uses, leaves the kind unstated. A type for a chat model that sees images adds image input to
// the facts.
func outputKind(word string, facts *provider.Facts) string {
	switch strings.ToLower(strings.TrimSpace(word)) {
	case "chat", "llm", "language", "text", "completion", "chat.completion", "text-generation", "text_generation":
		return "chat"
	case "vlm", "image-text-to-text":
		seesImages(facts)
		return "chat"
	case "embedding", "embeddings", "text-embedding", "feature-extraction":
		return "embedding"
	case "image", "image-generation", "image_generation", "text-to-image", "image-gen":
		return "image"
	case "video", "video-generation", "video_generation", "text-to-video", "video-gen":
		return "video"
	case "speech", "tts", "text-to-speech", "audio-generation":
		return "speech"
	case "transcription", "stt", "speech-to-text", "automatic-speech-recognition":
		return "transcription"
	case "rerank", "reranking", "reranker":
		return "rerank"
	}
	return ""
}

// listedAbilities reads a listing's capabilities field: an object of flags, which LM Studio and other servers use, or a list of ability
// words, which Ollama uses.
func listedAbilities(raw any, facts *provider.Facts) {
	switch stated := raw.(type) {
	case map[string]any:
		if on, ok := supported(stated["vision"]); ok && on {
			seesImages(facts)
		}
		for _, key := range []string{"trained_for_tool_use", "tool_use", "tools", "function_calling"} {
			if on, ok := supported(stated[key]); ok && facts.Tools == provider.Unknown {
				facts.Tools = provider.TriOf(on)
			}
		}
		for _, key := range []string{"reasoning", "thinking"} {
			if on, ok := supported(stated[key]); ok && !facts.Reasoning.Known {
				facts.Reasoning.Known, facts.Reasoning.Takes = true, on
			}
		}
	case []any:
		words := lowered(texts(stated))
		if slices.Contains(words, "vision") {
			seesImages(facts)
		}
		if facts.Tools == provider.Unknown {
			facts.Tools = provider.TriOf(slices.Contains(words, "tools"))
		}
		if !facts.Reasoning.Known {
			facts.Reasoning.Known, facts.Reasoning.Takes = true, slices.Contains(words, "thinking")
		}
		if facts.Kind == "" {
			switch {
			case slices.Contains(words, "completion"):
				facts.Kind = "chat"
			case slices.Contains(words, "embedding"):
				facts.Kind = "embedding"
			}
		}
	}
}

// supported returns an ability a listing states as a flag, or as an object with its flag under supported
func supported(value any) (bool, bool) {
	if object, ok := value.(map[string]any); ok {
		value = object["supported"]
	}
	on, ok := value.(bool)
	return on, ok
}

// seesImages adds image input to the facts, with the text input every model that sees images takes.
func seesImages(facts *provider.Facts) {
	for _, input := range []string{"text", "image"} {
		if !slices.Contains(facts.Inputs, input) {
			facts.Inputs = append(facts.Inputs, input)
		}
	}
}

// SeesImages marks facts as accepting both text and image inputs.
func SeesImages(facts *provider.Facts) {
	seesImages(facts)
}

// listedReasoning takes the reasoning facts of a listed item: a reasoning object with efforts, a list of reasoning levels, and a thinking
// flag.
func listedReasoning(item map[string]any, reasoning *provider.Reasoning) {
	if stated, ok := item["reasoning"].(map[string]any); ok {
		reasoning.Known, reasoning.Takes = true, true
		reasoning.Efforts = lowered(texts(stated["supported_efforts"]))
		reasoning.Mandatory = config.Truthy(stated["mandatory"])
		reasoning.Default = strings.ToLower(text(stated["default_effort"]))
	}
	if levels, ok := item["supported_reasoning_levels"].([]any); ok {
		reasoning.Known, reasoning.Takes = true, len(levels) > 0
		reasoning.Efforts = nil
		for _, raw := range levels {
			level, _ := raw.(map[string]any)
			if effort := strings.ToLower(strings.TrimSpace(cmp.Or(text(level["effort"]), text(raw)))); effort != "" {
				reasoning.Efforts = append(reasoning.Efforts, effort)
			}
		}
		reasoning.Default = strings.ToLower(text(item["default_reasoning_level"]))
		reasoning.Toggle = slices.Contains(reasoning.Efforts, "none")
	}
	if thinking, ok := item["thinking"].(bool); ok {
		reasoning.Known, reasoning.Takes = true, thinking
	}
}

// Dev returns the facts that a models.dev entry states.
func Dev(id string, entry map[string]any) provider.Facts {
	facts := provider.Facts{ID: id, Title: text(entry["name"]), Canonical: text(entry["canonical_model_id"]), Window: limit(entry, "context"),
		MaxInput: limit(entry, "input"), MaxOutput: limit(entry, "output")}
	if modalities, ok := entry["modalities"].(map[string]any); ok {
		facts.Inputs, facts.Outputs = lowered(texts(modalities["input"])), lowered(texts(modalities["output"]))
	}
	facts.Kind = outputKind(text(entry["type"]), &facts)
	if served, ok := entry["provider"].(map[string]any); ok {
		if api := provider.APIOfPackage(text(served["npm"])); api != "" {
			facts.APIs = []provider.APIMode{api}
		}
	}
	if config.Truthy(entry["attachment"]) && !slices.Contains(facts.Inputs, "image") {
		facts.Inputs = append(facts.Inputs, "image")
	}
	stated := func(key string) provider.Tri {
		if value, ok := entry[key].(bool); ok {
			return provider.TriOf(value)
		}
		return provider.Unknown
	}
	facts.Tools, facts.Temperature, facts.Structured = stated("tool_call"), stated("temperature"), stated("structured_output")
	if takes, ok := entry["reasoning"].(bool); ok {
		facts.Reasoning.Known, facts.Reasoning.Takes = true, takes
	}
	if options, ok := entry["reasoning_options"].([]any); ok {
		facts.Reasoning.Known = true
		for _, raw := range options {
			option, _ := raw.(map[string]any)
			switch strings.ToLower(text(option["type"])) {
			case "toggle":
				facts.Reasoning.Toggle = true
			case "effort":
				facts.Reasoning.Efforts = lowered(texts(option["values"]))
				if lead := strings.ToLower(text(option["default"])); lead != "" {
					facts.Reasoning.Default = lead
				}
			case "budget_tokens", "budget":
				facts.Reasoning.Budget = true
			}
		}
		facts.Reasoning.Takes = facts.Reasoning.Takes || len(options) > 0
		facts.Reasoning.Mandatory = facts.Reasoning.Takes && !facts.Reasoning.Toggle && !slices.Contains(facts.Reasoning.Efforts, "none")
	}
	if carrier, ok := entry["interleaved"].(map[string]any); ok {
		facts.Reasoning.Carrier = text(carrier["field"])
	}
	cost, _ := entry["cost"].(map[string]any)
	facts.Price = devPrice(cost)
	if experimental, ok := entry["experimental"].(map[string]any); ok {
		modes, _ := experimental["modes"].(map[string]any)
		for name, raw := range modes {
			stated, _ := raw.(map[string]any)
			asks, _ := stated["provider"].(map[string]any)
			mode := provider.Mode{}
			mode.Body, _ = asks["body"].(map[string]any)
			if headers, ok := asks["headers"].(map[string]any); ok {
				mode.Headers = map[string]string{}
				for header, value := range headers {
					mode.Headers[header] = text(value)
				}
			}
			if price, ok := stated["cost"].(map[string]any); ok {
				mode.Price = devPrice(price)
			}
			if facts.Modes == nil {
				facts.Modes = map[string]provider.Mode{}
			}
			facts.Modes[strings.ToLower(name)] = mode
		}
	}
	facts.Deprecated = strings.EqualFold(text(entry["status"]), "deprecated")
	facts.Released = moment(entry["release_date"])
	return facts
}

// devPrice returns a models.dev cost object as a price in USD for a million tokens, with the first context tier as the price above its
// size. It is nil when the object states no price.
func devPrice(cost map[string]any) *provider.Price {
	read := func(source map[string]any) provider.Price {
		amount := func(key string) string {
			if n, ok := source[key].(float64); ok && n >= 0 {
				return strconv.FormatFloat(n, 'f', -1, 64)
			}
			return ""
		}
		return provider.Price{Input: amount("input"), Output: amount("output"), CacheRead: amount("cache_read"), CacheWrite: amount("cache_write"),
			URL: "https://models.dev", Version: FromDev}
	}
	price := read(cost)
	if price.Input == "" && price.Output == "" {
		return nil
	}
	if over, ok := cost["context_over_200k"].(map[string]any); ok {
		above := read(over)
		price.Threshold, price.Above = 200_000, &above
	}
	if tiers, ok := cost["tiers"].([]any); ok {
		for _, raw := range tiers {
			stated, _ := raw.(map[string]any)
			tier, _ := stated["tier"].(map[string]any)
			if size := positive(tier["size"]); size > 0 && strings.EqualFold(text(tier["type"]), "context") {
				above := read(stated)
				price.Threshold, price.Above = size, &above
				break
			}
		}
	}
	return &price
}

// firstText returns the first non-empty text under the keys.
func firstText(item map[string]any, keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(text(item[key])); value != "" {
			return value
		}
	}
	return ""
}

// firstList returns the first list that has an entry.
func firstList(lists ...[]string) []string {
	for _, list := range lists {
		if len(list) > 0 {
			return list
		}
	}
	return nil
}

func lowered(values []string) []string {
	out := values[:0:0]
	for _, value := range values {
		if value = strings.ToLower(strings.TrimSpace(value)); value != "" {
			out = append(out, value)
		}
	}
	return out
}

// moment returns the first value that reads as a time: seconds since 1970, or a date with or without a time of day.
func moment(values ...any) time.Time {
	for _, value := range values {
		switch stated := value.(type) {
		case float64:
			if stated > 0 {
				return time.Unix(int64(stated), 0).UTC()
			}
		case string:
			for _, layout := range []string{time.RFC3339, "2006-01-02", "2006-01"} {
				if at, err := time.Parse(layout, strings.TrimSpace(stated)); err == nil {
					return at
				}
			}
		}
	}
	return time.Time{}
}

const (
	listingCache = "provider_models_cache.json"
	learnedCache = "learned_models.json"
	// listingRetry is how long a listing that could not be read stands before the provider is asked again.
	listingRetry = time.Minute
	// listingStale is the age up to which a kept listing is still offered while a new read runs in the background.
	listingStale = 7 * 24 * time.Hour
	// localKept is how long the listing of a server on this machine is used, because its loaded models change.
	localKept = time.Minute
)

// listingRead is the outcome of reading a provider's listing once. endpoint is true when the rows come from the models path at an address
// that no plugin lists. stale is true when the rows are a kept listing that the provider has not confirmed within its time: one past that
// time, or one kept from before a read that failed. unlisted is the reason a read did not give any rows.
type listingRead struct {
	rows     []provider.Facts
	ok       bool
	endpoint bool
	stale    bool
	unlisted *Unlisted
}

// keptListing is one provider's listing in the cache file, with what it was read under: the identity of the route's credential and
// program, and the program's part of it alone, which a read with no credential at hand compares. Empty marks a server on this machine that
// was reached and listed no model, which stands only while fresh.
type keptListing struct {
	At       time.Time        `json:"at"`
	Rows     []provider.Facts `json:"rows"`
	Endpoint bool             `json:"endpoint,omitempty"`
	Account  string           `json:"account,omitempty"`
	Identity string           `json:"identity,omitempty"`
	Program  string           `json:"program,omitempty"`
	Empty    bool             `json:"empty,omitempty"`
}

// read returns the kept listing as a read. A server that listed no model has that as its reason.
func (k keptListing) read(stale bool) listingRead {
	read := listingRead{rows: k.Rows, ok: true, endpoint: k.Endpoint, stale: stale}
	if k.Empty {
		read.unlisted = &Unlisted{}
	}
	return read
}

// errForgotten stops the keeping of rows that a read began to fetch before Forget dropped them.
var errForgotten = errors.New("The model list was cleared while it was read, so its rows were not kept.")

// listingKey returns the key a route's listing and learned facts are cached under: the provider, its kind, its address and its account. A
// changed address or account finds no cached listing, so its listing is read immediately.
func listingKey(route provider.Route) string {
	return route.Provider + "\x00" + route.Spec + "\x00" + fingerprint(strings.TrimRight(route.BaseURL, "/")+"\x00"+route.Account)
}

// Listing returns every model the route's provider lists with the facts its listing states, and whether a listing was read now or
// earlier. A fresh cached copy is returned directly. An old copy is returned while a new read runs in the background, and a copy older than
// a week is replaced by a new read and stays in use when that read fails. A copy counts only when it was read under the route's identity:
// the same credential and the same program. refresh reads the provider now. When no plugin lists the route's kind, the models path at
// its base URL is read. A provider whose settings turn listing off lists the models picked for it, and no network is read.
func (m *Models) Listing(ctx context.Context, cfg *config.Config, route provider.Route, refresh bool) ([]provider.Facts, bool) {
	read := m.listing(ctx, cfg, route, refresh)
	return read.rows, read.ok
}

func (m *Models) listing(ctx context.Context, cfg *config.Config, route provider.Route, refresh bool) listingRead {
	if read, off := m.undiscovered(cfg, route); off {
		return read
	}
	kept, held := m.keptRow(cfg, route)
	// Inside the offline scope the kept listing answers at any age, and nothing is read or kept
	if IsOffline(ctx) {
		if !held {
			return listingRead{}
		}
		return kept.read(time.Since(kept.At) >= m.keptFor(cfg, route))
	}
	if held && !refresh {
		age := time.Since(kept.At)
		if age < m.keptFor(cfg, route) {
			return kept.read(false)
		}
		if age < listingStale {
			m.revalidate(ctx, cfg, route, true)
			return kept.read(true)
		}
	}
	got := m.readListing(ctx, cfg, route, refresh, refresh)
	if got.ok || !held || kept.Empty {
		return got
	}
	read := kept.read(true)
	read.unlisted = got.unlisted
	return read
}

// undiscovered returns, for a provider whose settings turn the reading of its models off, the models picked for it as its listing, or its
// default model when none is picked, without reading the network. off is false for every other route.
func (m *Models) undiscovered(cfg *config.Config, route provider.Route) (read listingRead, off bool) {
	if route.Provider == "" {
		return listingRead{}, false
	}
	if settings := cfg.View(providerconfig.Key).View(route.Provider); !settings.Exists() || settings.GetBool(providerconfig.Discover) {
		return listingRead{}, false
	}
	instance, known := m.providers.Instance(cfg, route.Provider)
	if !known {
		return listingRead{}, false
	}
	picked := instance.Models
	if len(picked) == 0 {
		picked = []string{instance.Model.Read}
	}
	read.ok = true
	for _, id := range picked {
		if id = strings.TrimSpace(id); id != "" {
			read.rows = append(read.rows, provider.Facts{ID: id})
		}
	}
	if len(read.rows) == 0 {
		read.unlisted = &Unlisted{None: true}
	}
	return read, true
}

// keptRow returns the route's row of the cache file, regardless of age, when it was read under the route's identity. An empty listing of
// a server on this machine counts only while fresh. Nothing is fetched.
func (m *Models) keptRow(cfg *config.Config, route provider.Route) (keptListing, bool) {
	s := m.of(cfg)
	kept, held := s.keptListings(s.file(listingCache))[listingKey(route)]
	if !held || kept.Identity != m.identity(cfg, route) || kept.Empty && time.Since(kept.At) >= m.keptFor(cfg, route) {
		return keptListing{}, false
	}
	return kept, true
}

// revalidate reads the route's listing in the background, unless a read of it under the route's identity runs. fresh asks every source to
// read again now, rather than give what it holds or a failed read that still stands.
func (m *Models) revalidate(ctx context.Context, cfg *config.Config, route provider.Route, fresh bool) {
	if IsOffline(ctx) {
		return
	}
	m.of(cfg).background("listing:"+listingKey(route)+"\x00"+m.identity(cfg, route), func() {
		m.readListing(context.WithoutCancel(ctx), cfg, route, fresh, false)
	})
}

// keptFor returns how long a route's listing is used before it is read again.
func (m *Models) keptFor(cfg *config.Config, route provider.Route) time.Duration {
	if route.Local || Local(route.BaseURL) {
		return localKept
	}
	return cfg.GetDuration(modelsconfig.KeptFor)
}

// readListing reads the route's listing now, one read at a time for each route and identity, and keeps the rows it gave with the identity
// they were read under, taken before the read starts. A server on this machine that was reached and listed no model is kept as such. fresh
// asks every source to read again now rather than give what it holds. forget first forgets what the probes of the route's server found,
// so a server that came back is asked now.
func (m *Models) readListing(ctx context.Context, cfg *config.Config, route provider.Route, fresh, forget bool) listingRead {
	s := m.of(cfg)
	key, identity, program := listingKey(route), m.identity(cfg, route), m.programOf(cfg, route)
	if forget {
		s.forgetServer(route.BaseURL)
	}
	return s.listings.Get(ctx, key+"\x00"+identity, fresh, func(ctx context.Context) (listingRead, time.Duration) {
		started := time.Now()
		// Every source reads the key the route sends, so a key command prints it once for the read
		if route.APIKey == "" && route.Token != nil {
			route.APIKey = minted(ctx, route)
		}
		unlisted := &Unlisted{}
		ctx = noting(Routed(ctx, cfg, route), unlisted)
		rows, ok := m.Registry.list(ctx, m.env(cfg, route, fresh))
		endpoint := false
		if !ok && unlisted.URL == "" && route.BaseURL != "" {
			rows, ok = m.Endpoint(ctx, cfg, route)
			endpoint = true
		}
		empty := ok && len(rows) == 0 && (route.Local || Local(route.BaseURL))
		if !ok || len(rows) == 0 && !empty {
			return listingRead{unlisted: m.unlistedOf(route, unlisted)}, listingRetry
		}
		rows = m.catalogMarkers(route, rows)
		kept := keptListing{At: time.Now(), Rows: rows, Endpoint: endpoint, Account: route.Account, Identity: identity, Program: program,
			Empty: empty}
		err := fsx.Update(s.file(listingCache), 0o600, func(old []byte) ([]byte, error) {
			// A read that started before Forget dropped the provider's listings keeps nothing, so the drop stands
			if s.forgotSince(key, started) {
				return nil, errForgotten
			}
			row, err := json.Marshal(kept)
			if err != nil {
				return nil, err
			}
			all := keptRaw(old)
			all[key] = row
			return json.Marshal(all)
		})
		s.listingFile.forget()
		s.forgetWindows()
		if err != nil && !errors.Is(err, errForgotten) {
			log.Debug().Err(err).Msg("A provider's model listing could not be saved")
		}
		read := listingRead{rows: rows, ok: true, endpoint: endpoint}
		if empty {
			read.unlisted = m.unlistedOf(route, unlisted)
		}
		return read, 0
	})
}

// catalogMarkers returns the rows of the route's listing, each stating whether its model takes cache markers when the route's kind, or the
// kind that claims the route's address, lists cache write prices to tell that: a model the listing prices a cache write for takes markers,
// and one it prices none for, or a write at zero, caches on its own. A row that states it already, or that has no price, keeps what it has.
func (m *Models) catalogMarkers(route provider.Route, rows []provider.Facts) []provider.Facts {
	if !m.Spec(route).CatalogMarkers {
		if claimed, ok := m.providers.ByHost(route.BaseURL); !ok || !claimed.CatalogMarkers {
			return rows
		}
	}
	rows = slices.Clone(rows)
	for i, row := range rows {
		if row.Markers == provider.Unknown && row.Price != nil {
			rate, ok := new(big.Rat).SetString(strings.TrimSpace(row.Price.At(time.Now()).CacheWrite))
			rows[i].Markers = provider.TriOf(ok && rate.Sign() > 0)
		}
	}
	return rows
}

// unlistedOf returns why a read of the route's listing gave no rows, with the address asked as the settings write it. A refusal from a
// kind whose listing refuses even a working key says nothing about the key, so it stands as a listing icebath can't read.
func (m *Models) unlistedOf(route provider.Route, unlisted *Unlisted) *Unlisted {
	if (unlisted.Status == http.StatusUnauthorized || unlisted.Status == http.StatusForbidden) && m.Spec(route).ListingRefusesKey {
		return &Unlisted{None: true}
	}
	if unlisted.URL != "" {
		unlisted.URL = route.Address.Put(unlisted.URL)
	}
	return unlisted
}

// programOf returns a digest of the program the route runs, the part of its identity that a read with no credential at hand can take. It is
// empty for a route that runs no program.
func (m *Models) programOf(cfg *config.Config, route provider.Route) string {
	parts, runs := m.program(cfg, route)
	if !runs {
		return ""
	}
	return fingerprint("program|" + strings.Join(parts, "|"))
}

// keptListings returns the listings in the cache file, decoded once for each version of the file. A file that is not valid JSON counts as
// empty, and a row that can't be read is left out alone, so its provider is read again and the other rows stay.
func (s *state) keptListings(path string) map[string]keptListing {
	all, _, _ := s.listingFile.read(path, func() map[string]keptListing {
		raw, err := fsx.ReadJSON[map[string]json.RawMessage](path)
		if err != nil {
			log.Debug().Err(err).Msg("A provider model listing cache could not be read")
		}
		kept := make(map[string]keptListing, len(raw))
		for key, row := range raw {
			var listing keptListing
			if err := json.Unmarshal(row, &listing); err != nil {
				log.Debug().Err(err).Msg("A provider's kept model listing could not be read")
				continue
			}
			kept[key] = listing
		}
		return kept
	})
	return all
}

// keptRaw returns the rows of the cache file's bytes, each as it is written, so a change of one row keeps every other row, one that can't
// be read included. Bytes that are not a JSON object count as no rows.
func keptRaw(old []byte) map[string]json.RawMessage {
	all := map[string]json.RawMessage{}
	if json.Unmarshal(old, &all) != nil || all == nil {
		return map[string]json.RawMessage{}
	}
	return all
}

// kept returns the route's listing from the cache file, regardless of age, when it was read under the route's identity. Nothing is fetched.
func (m *Models) kept(cfg *config.Config, route provider.Route) ([]provider.Facts, bool) {
	kept, held := m.keptRow(cfg, route)
	return kept.Rows, held
}

// keptOf returns the newest cached listing of the provider with the id, read with any account at any address by the program the provider
// runs now. Nothing is fetched.
func (m *Models) keptOf(cfg *config.Config, id string) ([]provider.Facts, bool) {
	route := provider.Route{Provider: id}
	if instance, ok := m.providers.Instance(cfg, id); ok {
		route = instanceRoute(instance)
	}
	return m.newestKept(cfg, route, "")
}

// keptForInstance returns the newest cached listing of the provider read by the program it runs now, preferring the listing for the
// instance's active account. Nothing is fetched.
func (m *Models) keptForInstance(cfg *config.Config, instance provider.Instance) ([]provider.Facts, bool) {
	route := instanceRoute(instance)
	if instance.Account != "" {
		if rows, ok := m.newestKept(cfg, route, instance.Account); ok {
			return rows, true
		}
	}
	return m.newestKept(cfg, route, "")
}

// newestKept returns the newest cached listing of the route's provider that the program the route runs gave, read with the account when
// one is given. A read with no credential at hand can't tell the identity of a credential, so it compares the program alone. An empty
// listing of a server on this machine counts only while fresh. Nothing is fetched.
func (m *Models) newestKept(cfg *config.Config, route provider.Route, account string) ([]provider.Facts, bool) {
	s := m.of(cfg)
	program := m.programOf(cfg, route)
	var newest keptListing
	found := false
	for key, kept := range s.keptListings(s.file(listingCache)) {
		owner, _, _ := strings.Cut(key, "\x00")
		switch {
		case owner != route.Provider || kept.Program != program || account != "" && kept.Account != account:
		case kept.Empty && time.Since(kept.At) >= localKept:
		case !found || kept.At.After(newest.At):
			newest, found = kept, true
		}
	}
	return newest.Rows, found
}

// instanceRoute returns the route a provider of the profile takes with no credential at hand: its kind as its settings resolve it, its
// address and the account it uses.
func instanceRoute(instance provider.Instance) provider.Route {
	spec := instance.Spec
	return provider.Route{Provider: instance.ID, Spec: spec.Name, BaseURL: spec.BaseURL, Address: instance.Address, Mode: spec.Mode,
		Auth: spec.Auth, KeyHeader: spec.KeyHeader, Local: spec.Local, Account: instance.Account, Resolved: &spec}
}

// CachedCatalog returns the route's catalog from the kept listing alone, never waiting on the network: rows of the current identity,
// fresh or stale, and starts a background read when the row is stale or missing. ok is false when no row of the identity is kept, and the
// catalog then holds the models.dev registry's models for the route's kind, marked as a stand-in. A provider whose settings turn listing
// off has the models picked for it.
func (m *Models) CachedCatalog(cfg *config.Config, route provider.Route) (Catalog, bool) {
	ctx := context.Background()
	if read, off := m.undiscovered(cfg, route); off {
		catalog := m.catalogOf(ctx, cfg, route, read.rows)
		if len(catalog.Rows) == 0 {
			catalog.Unlisted = read.unlisted
		}
		return catalog, true
	}
	kept, held := m.keptRow(cfg, route)
	if !held {
		m.revalidate(ctx, cfg, route, false)
		catalog := m.catalogOf(ctx, cfg, route, m.Registered(cfg, route, false))
		catalog.StandIn = len(catalog.Rows) > 0
		return catalog, false
	}
	read := kept.read(time.Since(kept.At) >= m.keptFor(cfg, route))
	if read.stale {
		m.revalidate(ctx, cfg, route, true)
	}
	rows := read.rows
	if read.stale {
		rows = confirmed(rows)
	}
	catalog := m.catalogOf(ctx, cfg, route, rows)
	catalog.Stale = read.stale
	if len(catalog.Rows) == 0 {
		catalog.Unlisted = read.unlisted
	}
	return catalog, true
}

// Warm reads, in the background and at most one at a time for each route, the listings of the routes that have no fresh row. A stale row
// is read again from every source now; a route with no row is not asked again while its last failed read still stands.
func (m *Models) Warm(ctx context.Context, cfg *config.Config, routes []provider.Route) {
	for _, route := range routes {
		if _, off := m.undiscovered(cfg, route); off {
			continue
		}
		kept, held := m.keptRow(cfg, route)
		if held && time.Since(kept.At) < m.keptFor(cfg, route) {
			continue
		}
		m.revalidate(ctx, cfg, route, held)
	}
}

// Forget drops the kept listings of the provider with the id, every provider's for an empty id, under the cache file's lock. A read of them
// that runs keeps nothing, and the next read asks the provider again.
func (m *Models) Forget(cfg *config.Config, id string) error {
	s := m.of(cfg)
	prefix, who := "", "every provider"
	if id = strings.ToLower(strings.TrimSpace(id)); id != "" {
		prefix, who = id+"\x00", id
	}
	s.markForgotten(prefix)
	path := s.file(listingCache)
	var err error
	if _, missing := os.Stat(path); !errors.Is(missing, fs.ErrNotExist) {
		err = fsx.Update(path, 0o600, func(old []byte) ([]byte, error) {
			all := keptRaw(old)
			for key := range all {
				if strings.HasPrefix(key, prefix) {
					delete(all, key)
				}
			}
			return json.Marshal(all)
		})
	}
	s.listingFile.forget()
	s.listings.Drop(prefix)
	s.forgetWindows()
	if err != nil {
		return fmt.Errorf("The model lists kept for %s could not be cleared: %w", who, err)
	}
	return nil
}

// Find returns the row with the id, matched exactly and then without regard to case.
func Find(rows []provider.Facts, id string) (provider.Facts, bool) {
	for _, row := range rows {
		if row.ID == id {
			return row, true
		}
	}
	for _, row := range rows {
		if strings.EqualFold(row.ID, id) {
			return row, true
		}
	}
	return provider.Facts{}, false
}

// Facts returns everything known about the route's model. Each fact comes from the first source that states it: the profile's overrides
// for the model and then for every model of its provider, the provider's listing, what the provider's replies and refusals taught on this
// profile, the models.dev registry (and its row for the model's canonical id), then a server on this machine or at an address no kind
// claims that reports on its models. A window a refusal stated is the model's limit unless an override sets a window. The overrides for
// every provider fill in only for a model that no source knows and that its provider's overrides do not mention.
func (m *Models) Facts(ctx context.Context, cfg *config.Config, route provider.Route) provider.Facts {
	if strings.TrimSpace(route.Model) == "" {
		return provider.Facts{ID: route.Model}
	}
	var row *provider.Facts
	if rows, ok := m.Listing(ctx, cfg, route, false); ok {
		if found, ok := Find(rows, route.Model); ok {
			row = &found
		}
	}
	return m.merged(ctx, cfg, route, row, true)
}

// merged returns a model's facts in the Facts order, with row as its listing row when the listing has one. The model is the row's model
// when a row is given, otherwise the route's model. serve asks a server on this machine about the model.
func (m *Models) merged(ctx context.Context, cfg *config.Config, route provider.Route, row *provider.Facts, serve bool) provider.Facts {
	if row != nil {
		route.Model = row.ID
	}
	explicit, every := m.explicit(cfg, route), m.every(cfg, route)
	facts := m.overrideFacts(cfg, explicit, every)
	set, setOutput, caching := facts.Window, facts.MaxOutput, facts.Caching
	known := false
	if row != nil {
		facts.Fill(*row)
		known = true
	}
	learned := m.Learned(cfg, route)
	facts.Fill(learned)
	if registered, ok := m.devFacts(cfg, route, route.Model); ok {
		facts.Fill(registered)
		known = true
	}
	if facts.Canonical != "" && !strings.EqualFold(facts.Canonical, route.Model) {
		if registered, ok := m.devFacts(cfg, route, facts.Canonical); ok {
			facts.Fill(registered)
			known = true
		}
	}
	// A maker no source of the route states is the one models.dev lists the model under, by its id and then by its canonical id
	if strings.TrimSpace(facts.Vendor) == "" {
		facts.Vendor = cmp.Or(m.maker(cfg, route.Model), m.maker(cfg, facts.Canonical))
	}
	if serve {
		if served, ok := m.Served(ctx, cfg, route); ok {
			facts.Fill(served)
			known = true
		}
	}
	if !known && explicit == nil && every == nil {
		facts.Fill(m.overrideFacts(cfg, m.fallback(cfg)))
	}
	// Whether the model takes cache markers is what the overrides set for caching, then what the cache was seen to read back, and only then
	// what the listing's cache write price tells
	switch {
	case caching != provider.Unknown:
		facts.Markers = caching
	case learned.Markers != provider.Unknown:
		facts.Markers = learned.Markers
	}
	if adjust := m.Spec(route).Adjust; adjust != nil {
		adjust(route, cfg.View(providerconfig.Key).View(route.Provider), &facts)
		if set > 0 {
			facts.Window = set
		}
	}
	if set == 0 && learned.Window > 0 && (facts.Window == 0 || learned.Window < facts.Window) {
		facts.Window = learned.Window
	}
	// An output limit that the provider's refusal stated is a ceiling over the listing's
	if setOutput == 0 && learned.MaxOutput > 0 && (facts.MaxOutput == 0 || learned.MaxOutput < facts.MaxOutput) {
		facts.MaxOutput = learned.MaxOutput
	}
	// A least output cap that the provider's refusal stated stands over a smaller one another source states
	facts.MinOutput = max(facts.MinOutput, learned.MinOutput)
	facts.ID = route.Model
	return facts.Clone()
}

// overrideFacts returns the facts entries of the profile's model overrides set, the entry nearest the model first: each fact from the
// first entry that sets it validly. A value that is not valid is warned of once and left out.
func (m *Models) overrideFacts(cfg *config.Config, overrides ...map[string]any) provider.Facts {
	var facts provider.Facts
	var shaped shape
	for _, override := range overrides {
		if override == nil {
			continue
		}
		facts.Fill(m.entryFacts(cfg, override))
		shaped = shaped.under(m.shapeOf(cfg, override))
	}
	shaped.state(&facts)
	return facts
}

// entryFacts returns the facts one entry of the overrides sets beside the shape of its model's requests.
func (m *Models) entryFacts(cfg *config.Config, override map[string]any) provider.Facts {
	var facts provider.Facts
	facts.Window, _ = m.overrideInt(cfg, override, modelsconfig.OverrideContext)
	if on, ok := m.overrideFlag(cfg, override, modelsconfig.OverrideTools); ok {
		facts.Tools = provider.TriOf(on)
	}
	if on, ok := m.overrideFlag(cfg, override, modelsconfig.OverrideVision); ok {
		facts.Inputs = []string{"text"}
		if on {
			facts.Inputs = append(facts.Inputs, "image")
		}
	}
	if on, ok := m.overrideFlag(cfg, override, modelsconfig.OverrideReasoning); ok {
		facts.Reasoning.Known, facts.Reasoning.Takes = true, on
	}
	m.switches(cfg, override, &facts)
	return facts
}

// Abilities returns what a model can do, as a list a user reads, or "text only" when no source states an ability of note.
func Abilities(facts provider.Facts) string {
	var out []string
	for _, flag := range []struct {
		on    bool
		label string
	}{{facts.Reasoning.Takes, "reasoning"}, {facts.Tools == provider.Yes, "tools"}, {facts.Takes("image"), "images"},
		{facts.Takes("pdf"), "PDFs"}, {facts.Takes("audio"), "audio"}, {facts.Structured == provider.Yes, "structured output"}} {
		if flag.on {
			out = append(out, flag.label)
		}
	}
	if len(out) == 0 {
		return "text only"
	}
	return strings.Join(out, ", ")
}

// learnedModel is what one model's replies and refusals taught on one route: the facts, and the pace of its successful replies.
type learnedModel struct {
	Facts provider.Facts `json:"facts"`
	Paces []Pace         `json:"paces,omitempty"`
}

// learnedAll returns every learned model, by route key and then model id, decoded once for each version of the file.
func (m *Models) learnedAll(cfg *config.Config) map[string]map[string]learnedModel {
	s := m.of(cfg)
	path := s.file(learnedCache)
	all, _, _ := s.learnedFile.read(path, func() map[string]map[string]learnedModel {
		learned, err := fsx.ReadJSON[map[string]map[string]learnedModel](path)
		if err != nil {
			log.Debug().Err(err).Msg("The learned model facts could not be read")
		}
		return learned
	})
	return all
}

// Learned returns the facts that the provider's replies and refusals taught about the route's model on this profile.
func (m *Models) Learned(cfg *config.Config, route provider.Route) provider.Facts {
	return m.learnedAll(cfg)[listingKey(route)][route.Model].Facts.Clone()
}

// Learn records facts that a reply or a refusal of the route's provider taught about the route's model. change gets the facts learned so
// far and edits them. The facts are saved for the provider's address and account, so another account learns for itself.
func (m *Models) Learn(cfg *config.Config, route provider.Route, change func(learned *provider.Facts)) {
	m.learn(cfg, route, func(learned *learnedModel) {
		facts := learned.Facts.Clone()
		facts.ID = route.Model
		change(&facts)
		learned.Facts = facts
	})
}

// learn changes what was learned about the route's model under the file's lock, then forgets the windows found for routes.
func (m *Models) learn(cfg *config.Config, route provider.Route, change func(learned *learnedModel)) {
	if strings.TrimSpace(route.Model) == "" {
		return
	}
	s := m.of(cfg)
	path := s.file(learnedCache)
	key := listingKey(route)
	err := fsx.Update(path, 0o600, func(old []byte) ([]byte, error) {
		all := map[string]map[string]learnedModel{}
		if json.Unmarshal(old, &all) != nil || all == nil {
			all = map[string]map[string]learnedModel{}
		}
		if all[key] == nil {
			all[key] = map[string]learnedModel{}
		}
		learned := all[key][route.Model]
		change(&learned)
		all[key][route.Model] = learned
		return json.Marshal(all)
	})
	s.learnedFile.forget()
	s.forgetWindows()
	if err != nil {
		log.Debug().Err(err).Str("model", route.Model).Msg("A learned model fact could not be saved")
	}
}

// LearnWindow records the context window that the route's provider stated in a refusal of a request that was too long. From then on the
// window is the limit for ContextLength, unless an override sets a window.
func (m *Models) LearnWindow(cfg *config.Config, route provider.Route, window int) {
	if window <= 0 {
		log.Warn().Str("model", route.Model).Int("window", window).Msg("A window that is not positive was not saved")
		return
	}
	m.Learn(cfg, route, func(learned *provider.Facts) { learned.Window = window })
	log.Info().Str("model", route.Model).Str("address", route.Shown()).Int("window", window).
		Msg("A model's context window was set from a provider's refusal")
}

// ForgetWindow forgets the window learned for the route's model and the facts a server on this machine reported, so the next request finds
// the window again.
func (m *Models) ForgetWindow(cfg *config.Config, route provider.Route) {
	s := m.of(cfg)
	s.mu.Lock()
	for key := range s.probes {
		if key.model == route.Model && key.base == strings.TrimRight(route.BaseURL, "/") {
			delete(s.probes, key)
		}
	}
	s.mu.Unlock()
	if m.Learned(cfg, route).Window == 0 {
		s.forgetWindows()
		return
	}
	m.Learn(cfg, route, func(learned *provider.Facts) { learned.Window = 0 })
}

// LearnRefusal records that the route's provider refused a request field for the route's model, and the remedy the refusal gave, such as
// the value it takes or "omit". Facts.Refused reads it back.
func (m *Models) LearnRefusal(cfg *config.Config, route provider.Route, field, remedy string) {
	field = strings.TrimSpace(field)
	if field == "" {
		return
	}
	m.Learn(cfg, route, func(learned *provider.Facts) {
		if learned.Refused == nil {
			learned.Refused = map[string]string{}
		}
		learned.Refused[field] = remedy
	})
}

// Refusals returns the request fields the route's provider refused for the route's model on this profile, each with the remedy the
// refusal gave.
func (m *Models) Refusals(cfg *config.Config, route provider.Route) map[string]string {
	return m.Learned(cfg, route).Refused
}

// Pace records one successful reply's pace: the time from sending the request to the reply's first event, and the longest silence between
// two of its events.
type Pace struct {
	At         time.Time     `json:"at"`
	FirstEvent time.Duration `json:"first_event"`
	Silence    time.Duration `json:"silence"`
}

// Floor is the minimum time a transport waits for a model on a route: for a reply's first event, and between two events. A part is 0 when
// no successful reply was observed, and the transport then uses its kind-wide default.
type Floor struct {
	FirstEvent time.Duration
	Silence    time.Duration
}

const (
	// pacesKept is how many recent successful replies the floor is taken from.
	pacesKept = 16
	// paceMargin is how many times the slowest recent reply a floor allows.
	paceMargin = 2
)

// Observe records one successful reply's pace for the route's model: the time to its first event and the longest silence between two
// events.
func (m *Models) Observe(cfg *config.Config, route provider.Route, firstEvent, silence time.Duration) {
	if firstEvent <= 0 && silence <= 0 {
		return
	}
	m.learn(cfg, route, func(learned *learnedModel) {
		learned.Facts.ID = route.Model
		learned.Paces = append(learned.Paces, Pace{At: time.Now(), FirstEvent: max(firstEvent, 0), Silence: max(silence, 0)})
		if len(learned.Paces) > pacesKept {
			learned.Paces = slices.Clone(learned.Paces[len(learned.Paces)-pacesKept:])
		}
	})
}

// TimeoutFloor returns the minimum time a transport waits for the route's model, from the recent successful replies observed on this
// profile: twice the slowest reply's time, for the first event and for a silence.
func (m *Models) TimeoutFloor(cfg *config.Config, route provider.Route) Floor {
	var floor Floor
	for _, pace := range m.learnedAll(cfg)[listingKey(route)][route.Model].Paces {
		floor.FirstEvent = max(floor.FirstEvent, pace.FirstEvent*paceMargin)
		floor.Silence = max(floor.Silence, pace.Silence*paceMargin)
	}
	return floor
}
