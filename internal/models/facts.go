package models

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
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

// List reads the listing for a route on the Listing's kind.
func (l Listing) List(ctx context.Context, env *Env) ([]provider.Facts, bool) {
	route := env.Route
	if route.Spec != l.Provider {
		return nil, false
	}
	if l.Public {
		route.APIKey = ""
	}
	items, ok := Fetch(ctx, env.Config, route, l.URL)
	if !ok {
		return nil, false
	}
	return Rows(items, l.Read), true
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
	headers := map[string]string{"Accept": "application/json", "User-Agent": provider.UserAgent("icebath-cli")}
	if route.APIKey != "" {
		headers["Authorization"] = "Bearer " + route.APIKey
	}
	maps.Copy(headers, route.Headers)
	data, err := GetJSON(Routed(ctx, cfg, route), cfg, target, 8*time.Second, headers)
	if err != nil {
		return nil, false
	}
	if items, ok := listedItems(data); ok {
		return items, true
	}
	noted(ctx, func(u *Unlisted) { u.URL, u.Shape = target, true })
	return nil, false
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
		if on, ok := stated["vision"].(bool); ok && on {
			seesImages(facts)
		}
		for _, key := range []string{"trained_for_tool_use", "tool_use", "tools", "function_calling"} {
			if on, ok := stated[key].(bool); ok && facts.Tools == provider.Unknown {
				facts.Tools = provider.TriOf(on)
			}
		}
		for _, key := range []string{"reasoning", "thinking"} {
			if on, ok := stated[key].(bool); ok && !facts.Reasoning.Known {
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
			if n, ok := source[key].(float64); ok {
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
// that no plugin lists. unlisted is the reason a read did not give any rows.
type listingRead struct {
	rows     []provider.Facts
	ok       bool
	endpoint bool
	unlisted *Unlisted
}

// keptListing is one provider's listing in the cache file.
type keptListing struct {
	At       time.Time        `json:"at"`
	Rows     []provider.Facts `json:"rows"`
	Endpoint bool             `json:"endpoint,omitempty"`
	Account  string           `json:"account,omitempty"`
}

func (k keptListing) read() listingRead {
	return listingRead{rows: k.Rows, ok: true, endpoint: k.Endpoint}
}

// listingKey returns the key a route's listing and learned facts are cached under: the provider, its kind, its address and its account. A
// changed address or account finds no cached listing, so its listing is read immediately.
func listingKey(route provider.Route) string {
	return route.Provider + "\x00" + route.Spec + "\x00" + fingerprint(strings.TrimRight(route.BaseURL, "/")+"\x00"+route.Account)
}

// Listing returns every model the route's provider lists with the facts its listing states, and whether a listing was read now or
// earlier. A fresh cached copy is returned directly. An old copy is returned while a new read runs in the background, and a copy older than
// a week is replaced by a new read and stays in use when that read fails. refresh reads the provider now. When no plugin lists the route's
// kind, the models path at its base URL is read.
func (m *Models) Listing(ctx context.Context, cfg *config.Config, route provider.Route, refresh bool) ([]provider.Facts, bool) {
	read := m.listing(ctx, cfg, route, refresh)
	return read.rows, read.ok
}

func (m *Models) listing(ctx context.Context, cfg *config.Config, route provider.Route, refresh bool) listingRead {
	s := m.of(cfg)
	key := listingKey(route)
	kept, held := s.keptListings(s.file(listingCache))[key]
	if held && !refresh {
		age := time.Since(kept.At)
		if age < m.keptFor(cfg, route) {
			return kept.read()
		}
		if age < listingStale {
			s.background("listing:"+key, func() { m.readListing(context.WithoutCancel(ctx), cfg, route, true) })
			return kept.read()
		}
	}
	got := m.readListing(ctx, cfg, route, refresh)
	if got.ok || !held {
		return got
	}
	read := kept.read()
	read.unlisted = got.unlisted
	return read
}

// keptFor returns how long a route's listing is used before it is read again.
func (m *Models) keptFor(cfg *config.Config, route provider.Route) time.Duration {
	if route.Local || Local(route.BaseURL) {
		return localKept
	}
	return cfg.GetDuration(modelsconfig.KeptFor)
}

// readListing reads the route's listing now, one read at a time for each route, and saves the rows it gave.
func (m *Models) readListing(ctx context.Context, cfg *config.Config, route provider.Route, refresh bool) listingRead {
	s := m.of(cfg)
	key := listingKey(route)
	return s.listings.Get(ctx, key, refresh, func(ctx context.Context) (listingRead, time.Duration) {
		unlisted := &Unlisted{}
		ctx = noting(Routed(ctx, cfg, route), unlisted)
		rows, ok := m.Registry.list(ctx, m.env(cfg, route, refresh))
		endpoint := false
		if !ok && unlisted.URL == "" && route.BaseURL != "" {
			rows, ok = m.Endpoint(ctx, cfg, route)
			endpoint = true
		}
		if !ok || len(rows) == 0 {
			if unlisted.URL != "" {
				unlisted.URL = route.Address.Put(unlisted.URL)
			}
			return listingRead{unlisted: unlisted}, listingRetry
		}
		path := s.file(listingCache)
		err := fsx.Update(path, 0o600, func(old []byte) ([]byte, error) {
			all := map[string]keptListing{}
			if json.Unmarshal(old, &all) != nil || all == nil {
				all = map[string]keptListing{}
			}
			all[key] = keptListing{At: time.Now(), Rows: rows, Endpoint: endpoint, Account: route.Account}
			return json.Marshal(all)
		})
		s.listingFile.forget()
		if err != nil {
			log.Debug().Err(err).Msg("A provider's model listing could not be saved")
		}
		return listingRead{rows: rows, ok: true, endpoint: endpoint}, 0
	})
}

// keptListings returns the listings in the cache file, decoded once for each version of the file. A file that is not valid JSON counts as
// empty.
func (s *state) keptListings(path string) map[string]keptListing {
	all, _, _ := s.listingFile.read(path, func() map[string]keptListing {
		kept, err := fsx.ReadJSON[map[string]keptListing](path)
		if err != nil {
			log.Debug().Err(err).Msg("A provider model listing cache could not be read")
		}
		return kept
	})
	return all
}

// kept returns the route's listing from the cache file, regardless of age. Nothing is fetched.
func (m *Models) kept(cfg *config.Config, route provider.Route) ([]provider.Facts, bool) {
	s := m.of(cfg)
	kept, held := s.keptListings(s.file(listingCache))[listingKey(route)]
	return kept.Rows, held
}

// keptOf returns the newest cached listing of the provider with the id, read with any account at any address. Nothing is fetched.
func (m *Models) keptOf(cfg *config.Config, id string) ([]provider.Facts, bool) {
	s := m.of(cfg)
	var newest keptListing
	found := false
	for key, kept := range s.keptListings(s.file(listingCache)) {
		if owner, _, _ := strings.Cut(key, "\x00"); owner == id && (!found || kept.At.After(newest.At)) {
			newest, found = kept, true
		}
	}
	return newest.Rows, found
}

// keptForInstance returns the newest cached listing of the provider, preferring the listing for the instance's active account.
func (m *Models) keptForInstance(cfg *config.Config, instance provider.Instance) ([]provider.Facts, bool) {
	if instance.Account != "" {
		s := m.of(cfg)
		var newest keptListing
		found := false
		for key, kept := range s.keptListings(s.file(listingCache)) {
			if owner, _, _ := strings.Cut(key, "\x00"); owner == instance.ID && kept.Account == instance.Account &&
				(!found || kept.At.After(newest.At)) {
				newest, found = kept, true
			}
		}
		if found {
			return newest.Rows, true
		}
	}
	return m.keptOf(cfg, instance.ID)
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
	facts := m.overrideFacts(cfg, explicit)
	facts.Fill(m.overrideFacts(cfg, every))
	set, setOutput := facts.Window, facts.MaxOutput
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
	if serve {
		if served, ok := m.Served(ctx, cfg, route); ok {
			facts.Fill(served)
			known = true
		}
	}
	if !known && explicit == nil && every == nil {
		facts.Fill(m.overrideFacts(cfg, m.fallback(cfg)))
	}
	if adjust := m.Spec(route).Adjust; adjust != nil {
		adjust(cfg.View(providerconfig.Key).View(route.Provider), &facts)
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
	facts.ID = route.Model
	return facts.Clone()
}

// overrideFacts returns the facts an entry of the profile's model overrides sets. A value that is not valid is warned of once and left
// out.
func (m *Models) overrideFacts(cfg *config.Config, override map[string]any) provider.Facts {
	var facts provider.Facts
	if override == nil {
		return facts
	}
	facts.Window, _ = m.overrideInt(cfg, override, modelsconfig.OverrideContext)
	if v, ok := override[modelsconfig.OverrideTools]; ok && v != nil {
		facts.Tools = provider.TriOf(config.Truthy(v))
	}
	if v, ok := override[modelsconfig.OverrideVision]; ok && v != nil {
		facts.Inputs = []string{"text"}
		if config.Truthy(v) {
			facts.Inputs = append(facts.Inputs, "image")
		}
	}
	if v, ok := override[modelsconfig.OverrideReasoning]; ok && v != nil {
		facts.Reasoning.Known, facts.Reasoning.Takes = true, config.Truthy(v)
	}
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
