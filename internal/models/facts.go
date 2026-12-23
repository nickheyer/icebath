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

	"github.com/lotekrelay/icebath/v2/internal/config"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Lister reads a provider's model listing and returns parsed Facts, or false if it cannot handle the route.
type Lister interface {
	List(ctx context.Context, env *Env) (rows []provider.Facts, ok bool)
}

// Listing implements Lister for OpenAI-style /models endpoints with optional public access and per-item enrichment.
type Listing struct {
	Provider string
	URL      string
	Public   bool
	Read     func(item map[string]any, facts *provider.Facts)
}

// Kinds returns the single provider kind handled by this Listing.
func (l Listing) Kinds() []string {
	return []string{l.Provider}
}

// List fetches the provider's model listing, using the spec URL for first-party routes or the route's base URL for relays.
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
	// Do not re-probe a relay that refused credentials or was unreachable.
	if unlisted, noting := ctx.Value(unlistedKey{}).(*Unlisted); env.Host == nil || strings.TrimSpace(route.BaseURL) == "" ||
		noting && unlisted.Refused() {
		return nil, false
	}
	return env.Host.Endpoint(ctx, env.Config, route)
}

// sameBase reports whether two base URLs share the same origin and path.
func sameBase(a, b string) bool {
	return httpx.SameBaseOrigin(a, b) && httpx.BasePath(a) == httpx.BasePath(b)
}

// Fetch retrieves and parses the model list array from modelsURL or route.BaseURL/models.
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

// minted resolves the route's API key or token command, returning "" on failure.
func minted(ctx context.Context, route provider.Route) string {
	if IsOffline(ctx) {
		return ""
	}
	key, err := route.Key(ctx)
	if err != nil {
		log.Debug().Err(err).Str("provider", route.Provider).Msg("Failed to resolve API key for model listing")
		return ""
	}
	return key
}

// listedItems extracts the model array from a bare JSON array or an object under "data" or "models".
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

// Rows maps raw JSON model items into Facts, applying read when non-nil.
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

// ChatIDs returns the IDs of visible chat models in listing order.
func ChatIDs(rows []provider.Facts) []string {
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.Chat() && !row.Hidden {
			ids = append(ids, row.ID)
		}
	}
	return ids
}

// Listed extracts model Facts from a raw JSON listing item, returning false if no model ID is present.
func Listed(item map[string]any) (provider.Facts, bool) {
	id := strings.TrimSpace(firstText(item, "id", "slug", "key", "model", "name"))
	id = strings.TrimPrefix(id, "models/")
	if id == "" {
		return provider.Facts{}, false
	}
	facts := provider.Facts{ID: id, Title: firstText(item, "display_name", "displayName", "title"), Vendor: firstText(item, "owned_by", "publisher",
		"organization", "provider_name", "providerName"), Canonical: firstText(item, "canonical_slug", "canonical_model_id"),
		Repo: firstText(item, "hugging_face_id"), About: firstText(item, "description", "summary")}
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

// outputKind maps provider type or task strings to canonical Facts.Kind values and adds image input for vision models.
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

// listedAbilities parses capability metadata from either an object map or a list of ability names.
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

// supported extracts a boolean capability flag from either a bool or a {"supported": bool} object.
func supported(value any) (bool, bool) {
	if object, ok := value.(map[string]any); ok {
		value = object["supported"]
	}
	on, ok := value.(bool)
	return on, ok
}

// seesImages ensures both "text" and "image" are present in facts.Inputs.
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

// listedReasoning extracts reasoning support, effort levels, and thinking flags from a model item.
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

// Dev parses a models.dev entry into provider.Facts.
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

// devPrice converts a models.dev cost object into per-million-token USD pricing with context-tier rates.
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

// firstText returns the first non-empty string value among keys in item.
func firstText(item map[string]any, keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(text(item[key])); value != "" {
			return value
		}
	}
	return ""
}

// firstList returns the first non-empty string slice.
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

// moment parses a Unix timestamp or date string into a time.Time.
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
	// listingRetry is the cooldown before retrying a failed model listing fetch.
	listingRetry = time.Minute
	// listingStale is the maximum age of a cached listing served while refreshing in the background.
	listingStale = 7 * 24 * time.Hour
	// localKept is the cache TTL for local model servers.
	localKept = time.Minute
)

// listingRead stores the result of a provider listing fetch, including staleness and any failure reason.
type listingRead struct {
	rows     []provider.Facts
	ok       bool
	endpoint bool
	stale    bool
	unlisted *Unlisted
}

// keptListing represents a cached provider listing along with its route identity and program fingerprint.
type keptListing struct {
	At       time.Time        `json:"at"`
	Rows     []provider.Facts `json:"rows"`
	Endpoint bool             `json:"endpoint,omitempty"`
	Account  string           `json:"account,omitempty"`
	Identity string           `json:"identity,omitempty"`
	Program  string           `json:"program,omitempty"`
	Empty    bool             `json:"empty,omitempty"`
}

// read converts a cached listing into a listingRead.
func (k keptListing) read(stale bool) listingRead {
	read := listingRead{rows: k.Rows, ok: true, endpoint: k.Endpoint, stale: stale}
	if k.Empty {
		read.unlisted = &Unlisted{}
	}
	return read
}

// errForgotten prevents an in-flight listing fetch from overwriting a cache cleared by Forget.
var errForgotten = errors.New("Model listing cache was cleared during fetch, discarding results.")

// listingKey returns the cache key for a route's listing and learned facts.
func listingKey(route provider.Route) string {
	return route.Provider + "\x00" + route.Spec + "\x00" + fingerprint(strings.TrimRight(route.BaseURL, "/")+"\x00"+route.Account)
}

// Listing returns the route's model listing from cache or network, refreshing stale entries in the background.
func (m *Models) Listing(ctx context.Context, cfg *config.Config, route provider.Route, refresh bool) ([]provider.Facts, bool) {
	read := m.listing(ctx, cfg, route, refresh)
	return read.rows, read.ok
}

func (m *Models) listing(ctx context.Context, cfg *config.Config, route provider.Route, refresh bool) listingRead {
	if read, off := m.undiscovered(cfg, route); off {
		return read
	}
	kept, held := m.keptRow(cfg, route)
	// Offline lookups return cached entries of any age without network requests.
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

// undiscovered returns configured models without network calls when discovery is disabled for the provider.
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

// keptRow returns the cached listing for route if it matches the current identity and is valid.
func (m *Models) keptRow(cfg *config.Config, route provider.Route) (keptListing, bool) {
	s := m.of(cfg)
	kept, held := s.keptListings(s.file(listingCache))[listingKey(route)]
	if !held || kept.Identity != m.identity(cfg, route) || kept.Empty && time.Since(kept.At) >= m.keptFor(cfg, route) {
		return keptListing{}, false
	}
	return kept, true
}

// revalidate refreshes the route's listing asynchronously unless a fetch is already running.
func (m *Models) revalidate(ctx context.Context, cfg *config.Config, route provider.Route, fresh bool) {
	if IsOffline(ctx) {
		return
	}
	m.of(cfg).background("listing:"+listingKey(route)+"\x00"+m.identity(cfg, route), func() {
		m.readListing(context.WithoutCancel(ctx), cfg, route, fresh, false)
	})
}

// keptFor returns the cache TTL for route.
func (m *Models) keptFor(cfg *config.Config, route provider.Route) time.Duration {
	if route.Local || Local(route.BaseURL) {
		return localKept
	}
	return cfg.GetDuration(modelsconfig.KeptFor)
}

// readListing fetches the route's listing, deduplicated per route and identity, and saves it to disk.
func (m *Models) readListing(ctx context.Context, cfg *config.Config, route provider.Route, fresh, forget bool) listingRead {
	s := m.of(cfg)
	key, identity, program := listingKey(route), m.identity(cfg, route), m.programOf(cfg, route)
	if forget {
		s.forgetServer(route.BaseURL)
	}
	return s.listings.Get(ctx, key+"\x00"+identity, fresh, func(ctx context.Context) (listingRead, time.Duration) {
		started := time.Now()
		// Resolve the API key once so all sources share the same minted credential.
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
			// Skip saving if Forget cleared this provider's cache after the fetch started.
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
			log.Debug().Err(err).Msg("Failed to save provider model listing cache")
		}
		read := listingRead{rows: rows, ok: true, endpoint: endpoint}
		if empty {
			read.unlisted = m.unlistedOf(route, unlisted)
		}
		return read, 0
	})
}

// catalogMarkers infers prompt-cache marker requirements from positive cache-write prices when Markers is unknown.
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

// unlistedOf formats the failure reason for an unlisted route, suppressing auth errors when ListingRefusesKey is set.
func (m *Models) unlistedOf(route provider.Route, unlisted *Unlisted) *Unlisted {
	if (unlisted.Status == http.StatusUnauthorized || unlisted.Status == http.StatusForbidden) && m.Spec(route).ListingRefusesKey {
		return &Unlisted{None: true}
	}
	if unlisted.URL != "" {
		unlisted.URL = route.Address.Put(unlisted.URL)
	}
	return unlisted
}

// programOf returns a fingerprint of the route's launched binary and credential files, or "" if unused.
func (m *Models) programOf(cfg *config.Config, route provider.Route) string {
	parts, runs := m.program(cfg, route)
	if !runs {
		return ""
	}
	return fingerprint("program|" + strings.Join(parts, "|"))
}

// keptListings decodes the cached listings map for the current file version, skipping invalid entries.
func (s *state) keptListings(path string) map[string]keptListing {
	all, _, _ := s.listingFile.read(path, func() map[string]keptListing {
		raw, err := fsx.ReadJSON[map[string]json.RawMessage](path)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to read provider model listing cache")
		}
		kept := make(map[string]keptListing, len(raw))
		for key, row := range raw {
			var listing keptListing
			if err := json.Unmarshal(row, &listing); err != nil {
				log.Debug().Err(err).Msg("Failed to decode cached model listing entry")
				continue
			}
			kept[key] = listing
		}
		return kept
	})
	return all
}

// keptRaw decodes the raw cache JSON object so updates preserve unrelated entries.
func keptRaw(old []byte) map[string]json.RawMessage {
	all := map[string]json.RawMessage{}
	if json.Unmarshal(old, &all) != nil || all == nil {
		return map[string]json.RawMessage{}
	}
	return all
}

// kept returns the cached listing rows for route without making network requests.
func (m *Models) kept(cfg *config.Config, route provider.Route) ([]provider.Facts, bool) {
	kept, held := m.keptRow(cfg, route)
	return kept.Rows, held
}

// keptOf returns the newest cached listing for provider id matching the current launched program.
func (m *Models) keptOf(cfg *config.Config, id string) ([]provider.Facts, bool) {
	route := provider.Route{Provider: id}
	if instance, ok := m.providers.Instance(cfg, id); ok {
		route = instanceRoute(instance)
	}
	return m.newestKept(cfg, route, "")
}

// keptForInstance returns the newest cached listing for instance, preferring the active account.
func (m *Models) keptForInstance(cfg *config.Config, instance provider.Instance) ([]provider.Facts, bool) {
	route := instanceRoute(instance)
	if instance.Account != "" {
		if rows, ok := m.newestKept(cfg, route, instance.Account); ok {
			return rows, true
		}
	}
	return m.newestKept(cfg, route, "")
}

// newestKept returns the newest cached listing for route matching the launched program and optional account.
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

// instanceRoute builds a credential-free Route from a provider instance.
func instanceRoute(instance provider.Instance) provider.Route {
	spec := instance.Spec
	return provider.Route{Provider: instance.ID, Spec: spec.Name, BaseURL: spec.BaseURL, Address: instance.Address, Mode: spec.Mode,
		Auth: spec.Auth, KeyHeader: spec.KeyHeader, Local: spec.Local, Account: instance.Account, Resolved: &spec}
}

// CachedCatalog builds a Catalog solely from cached listings (or models.dev fallback) and triggers background refreshes when stale.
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
		catalog := m.catalogOf(ctx, cfg, route, m.unrefused(cfg, route, curate(m.Registered(cfg, route, false), m.curatedFor(ctx, cfg, route, false, false), true)))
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
	catalog := m.catalogOf(ctx, cfg, route, curate(rows, m.curatedFor(ctx, cfg, route, false, false), false))
	catalog.Stale = read.stale
	if len(catalog.Rows) == 0 {
		catalog.Unlisted = read.unlisted
	}
	return catalog, true
}

// Warm asynchronously refreshes listings for routes lacking fresh cached entries.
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

// Forget clears cached listings for id (or all providers if empty) and prevents in-flight fetches from saving stale rows.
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
		return fmt.Errorf("Failed to clear cached model lists for %s: %w", who, err)
	}
	return nil
}

// Find returns the row matching id, preferring an exact match before a case-insensitive match.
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

// Facts merges model metadata from overrides, provider listings, learned facts, models.dev, and local probes.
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

// merged resolves Facts in precedence order using row if provided, optionally probing local servers.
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
	// Infer vendor from models.dev when no route source specifies it.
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
	// Apply cache-marker precedence: explicit caching override, learned marker observation, then listing cache-write price.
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
	// Cap max output tokens with any lower limit learned from a provider refusal.
	if setOutput == 0 && learned.MaxOutput > 0 && (facts.MaxOutput == 0 || learned.MaxOutput < facts.MaxOutput) {
		facts.MaxOutput = learned.MaxOutput
	}
	// Enforce any higher minimum output token requirement learned from a provider refusal.
	facts.MinOutput = max(facts.MinOutput, learned.MinOutput)
	facts.ID = route.Model
	return facts.Clone()
}

// overrideFacts combines model override entries in precedence order, ignoring invalid values.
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

// entryFacts extracts model capability and limit facts from a single override entry.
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

// Abilities formats a model's key capabilities as a comma-separated string, or "text only".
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

// learnedModel stores facts and response-pace observations learned from provider interactions.
type learnedModel struct {
	Facts provider.Facts `json:"facts"`
	Paces []Pace         `json:"paces,omitempty"`
	// Gone records the provider's last refusal saying it does not serve the model, or nil.
	Gone *Gone `json:"gone,omitempty"`
}

// learnedAll returns all learned model facts keyed by route and model ID.
func (m *Models) learnedAll(cfg *config.Config) map[string]map[string]learnedModel {
	s := m.of(cfg)
	path := s.file(learnedCache)
	all, _, _ := s.learnedFile.read(path, func() map[string]map[string]learnedModel {
		learned, err := fsx.ReadJSON[map[string]map[string]learnedModel](path)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to read learned model facts")
		}
		return learned
	})
	return all
}

// Learned returns previously learned facts for the route's model.
func (m *Models) Learned(cfg *config.Config, route provider.Route) provider.Facts {
	return m.learnedAll(cfg)[listingKey(route)][route.Model].Facts.Clone()
}

// Learn updates and persists learned facts for the route's model.
func (m *Models) Learn(cfg *config.Config, route provider.Route, change func(learned *provider.Facts)) {
	m.learn(cfg, route, func(learned *learnedModel) {
		facts := learned.Facts.Clone()
		facts.ID = route.Model
		change(&facts)
		learned.Facts = facts
	})
}

// learn atomically updates the learned model cache file and expires cached route windows.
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
		log.Debug().Err(err).Str("model", route.Model).Msg("Failed to save learned model fact")
	}
}

// LearnWindow saves a smaller context window learned from a provider length-refusal error.
func (m *Models) LearnWindow(cfg *config.Config, route provider.Route, window int) {
	if window <= 0 {
		log.Warn().Str("model", route.Model).Int("window", window).Msg("Ignored non-positive learned context window")
		return
	}
	m.Learn(cfg, route, func(learned *provider.Facts) { learned.Window = window })
	log.Info().Str("model", route.Model).Str("address", route.Shown()).Int("window", window).
		Msg("Learned model context window from provider refusal")
}

// ForgetWindow clears any learned context window and local probe cache for the route's model.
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

// LearnRefusal records a rejected request field and its remedy for future requests.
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

// Refusals returns learned request field remedies for the route's model.
func (m *Models) Refusals(cfg *config.Config, route provider.Route) map[string]string {
	return m.Learned(cfg, route).Refused
}

// Pace records first-event latency and maximum inter-event silence for a successful stream.
type Pace struct {
	At         time.Time     `json:"at"`
	FirstEvent time.Duration `json:"first_event"`
	Silence    time.Duration `json:"silence"`
}

// Floor defines minimum stream timeout values derived from observed model latency.
type Floor struct {
	FirstEvent time.Duration
	Silence    time.Duration
}

const (
	// pacesKept is the number of recent response paces retained per model.
	pacesKept = 16
	// paceMargin multiplies the slowest observed pace to compute timeout floors.
	paceMargin = 2
)

// Observe records latency timings for a successful stream response.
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

// TimeoutFloor computes minimum stream timeouts from recent observed response paces.
func (m *Models) TimeoutFloor(cfg *config.Config, route provider.Route) Floor {
	var floor Floor
	for _, pace := range m.learnedAll(cfg)[listingKey(route)][route.Model].Paces {
		floor.FirstEvent = max(floor.FirstEvent, pace.FirstEvent*paceMargin)
		floor.Silence = max(floor.Silence, pace.Silence*paceMargin)
	}
	return floor
}
