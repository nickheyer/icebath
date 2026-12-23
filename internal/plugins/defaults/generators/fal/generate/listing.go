package generate

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/generation/shape"
	falconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/fal/config"
	"github.com/lotekrelay/icebath/v2/internal/speech/listing"
)

// FAL Platform API category filters.
const (
	textToImage  = "text-to-image"
	imageToImage = "image-to-image"
	textToVideo  = "text-to-video"
	imageToVideo = "image-to-video"
	videoToVideo = "video-to-video"
)

// upscaleSearch is the query term used to find upscaler endpoints within a category.
const upscaleSearch = "upscale"

const (
	// listWait is the HTTP timeout for a single FAL Platform API request.
	listWait = 60 * time.Second
	// pageSize and maxPages bound paginated FAL model listing fetches.
	pageSize = 100
	maxPages = 60
	// priceBatch is the number of endpoints queried per pricing request.
	priceBatch = 50
	// upscalerProbes is the maximum number of listed upscalers inspected to find one supporting a factor.
	upscalerProbes = 8
	// takesWait is the timeout for inspecting the active model's capabilities without a caller context.
	takesWait = 30 * time.Second
)

// headers returns Platform API request headers, including Authorization when an API key is configured.
func headers(cfg *config.Config) map[string]string {
	out := map[string]string{"Accept": "application/json"}
	if k := key(cfg); k != "" {
		out["Authorization"] = "Key " + k
	}
	return out
}

// categories returns the text-to-media and image-to-media FAL category names for kind.
func categories(kind generation.Kind) (string, string) {
	if kind == generation.Video {
		return textToVideo, imageToVideo
	}
	return textToImage, imageToImage
}

// modelList returns the FAL model listing configuration for kind.
func modelList(cfg *config.Config, kind generation.Kind) generation.Listing {
	return modelListAt(cfg, kind, falconfig.Platform)
}

// modelListAt returns the FAL model listing configuration for kind against platform.
func modelListAt(cfg *config.Config, kind generation.Kind, platform string) generation.Listing {
	return generation.Listing{Service: falconfig.Name, Name: string(kind), Source: []string{platform, key(cfg)},
		Read: func(ctx context.Context) ([]generation.Model, error) {
			text, image := categories(kind)
			return readModelsAt(ctx, cfg, kind, platform, url.Values{"category": {text}}, url.Values{"category": {image}})
		}}
}

// upscalerList returns the FAL upscaler listing configuration for kind.
func upscalerList(cfg *config.Config, kind generation.Kind) generation.Listing {
	category := imageToImage
	if kind == generation.Video {
		category = videoToVideo
	}
	return generation.Listing{Service: falconfig.Name, Name: string(kind) + "-upscale", Source: []string{falconfig.Platform, key(cfg)},
		Read: func(ctx context.Context) ([]generation.Model, error) {
			return readModels(ctx, cfg, kind, url.Values{"category": {category}, "q": {upscaleSearch}})
		}}
}

// readModels fetches endpoints for the given queries, pairs text and image variants, and attaches pricing.
func readModels(ctx context.Context, cfg *config.Config, kind generation.Kind, queries ...url.Values) ([]generation.Model, error) {
	return readModelsAt(ctx, cfg, kind, falconfig.Platform, queries...)
}

// readModelsAt fetches endpoints from platform for the given queries, pairs text and image variants, and attaches pricing.
func readModelsAt(ctx context.Context, cfg *config.Config, kind generation.Kind, platform string, queries ...url.Values) ([]generation.Model, error) {
	var rows []generation.Model
	for _, query := range queries {
		entries, err := pagesAt(ctx, cfg, platform, query)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if m, ok := row(entry, kind); ok && !slices.ContainsFunc(rows, func(other generation.Model) bool { return other.ID == m.ID }) {
				rows = append(rows, m)
			}
		}
	}
	paired(rows, kind)
	pricedAt(ctx, cfg, platform, rows)
	return rows, nil
}

// pagesAt fetches all paginated results for a FAL model listing query against platform.
func pagesAt(ctx context.Context, cfg *config.Config, platform string, query url.Values) ([]map[string]any, error) {
	var out []map[string]any
	cursor := ""
	for page := 0; page < maxPages; page++ {
		asked := url.Values{}
		for name, values := range query {
			asked[name] = values
		}
		asked.Set("limit", strconv.Itoa(pageSize))
		if cursor != "" {
			asked.Set("cursor", cursor)
		}
		address := platform + "/models?" + asked.Encode()
		reply, err := generation.Get(ctx, cfg.Getenv, address, headers(cfg), listWait)
		if err != nil {
			return nil, err
		}
		models, ok := reply["models"].([]any)
		if !ok {
			return nil, listing.Unexpected("FAL", address, reply)
		}
		for _, raw := range models {
			if entry, ok := raw.(map[string]any); ok {
				out = append(out, entry)
			}
		}
		more, _ := reply["has_more"].(bool)
		if cursor = generation.Text(reply, "next_cursor"); !more || cursor == "" {
			return out, nil
		}
	}
	log.Debug().Str("query", query.Encode()).Msg("FAL model listing reached page limit, omitting remaining endpoints")
	return out, nil
}

// row parses a FAL listing entry into a generation.Model, returning false if endpoint_id is missing.
func row(entry map[string]any, kind generation.Kind) (generation.Model, bool) {
	id, meta := generation.Text(entry, "endpoint_id"), generation.Object(entry["metadata"])
	if id == "" || meta == nil {
		return generation.Model{}, false
	}
	category := generation.Text(meta, "category")
	m := generation.Model{ID: id, Title: generation.Text(meta, "display_name"), Strengths: generation.Text(meta, "description"), Kind: kind,
		Extra: map[string]any{"category": category}}
	group := generation.Object(meta["group"])
	if key := generation.Text(group, "key"); key != "" {
		m.Extra["group"] = key
	}
	if label := generation.Text(group, "label"); label != "" && !strings.EqualFold(label, m.Title) {
		m.Title = strings.TrimSpace(m.Title + " (" + label + ")")
	}
	if status := generation.Text(meta, "status"); status != "" && status != "active" || entry["retires_at"] != nil {
		m.Deprecated = true
	}
	if replacement := generation.Text(entry, "replacement"); replacement != "" {
		m.Extra["replacement"] = replacement
	}
	switch {
	case strings.HasPrefix(category, "image-to-"):
		m.Inputs = []string{"image"}
	case strings.HasPrefix(category, "video-to-"):
		m.Inputs = []string{"video"}
	}
	return m, true
}

// categoryOf returns the model's FAL category, or "" if unset.
func categoryOf(m generation.Model) string {
	category, _ := m.Extra["category"].(string)
	return category
}

// textOf returns the paired text-to-media endpoint ID for an image-to-media model, or "" if none.
func textOf(m generation.Model) string {
	text, _ := m.Extra["text"].(string)
	return text
}

// paired links text-to-media and image-to-media endpoints in the same group or with matching ID prefixes.
func paired(rows []generation.Model, kind generation.Kind) {
	text, image := categories(kind)
	partners := make([]int, len(rows))
	for i := range rows {
		partners[i] = -1
		switch categoryOf(rows[i]) {
		case text:
			partners[i] = partner(rows, i, image)
		case image:
			partners[i] = partner(rows, i, text)
		}
	}
	for i := range rows {
		j := partners[i]
		switch categoryOf(rows[i]) {
		case text:
			rows[i].Modalities = []string{"text"}
			if j < 0 {
				continue
			}
			rows[i].Modalities = append(rows[i].Modalities, "image")
			if kind == generation.Video {
				rows[i].Image = rows[j].ID
			} else {
				rows[i].Edit = rows[j].ID
			}
		case image:
			rows[i].Modalities = []string{"image"}
			if j >= 0 {
				rows[i].Modalities = []string{"text", "image"}
				rows[i].Extra["text"] = rows[j].ID
			}
		}
	}
}

// partner returns the index of the best-matching partner endpoint in category, or -1 if none match.
func partner(rows []generation.Model, i int, category string) int {
	a := rows[i]
	group, _ := a.Extra["group"].(string)
	best := -1
	var bestRank [4]int
	for j, b := range rows {
		if j == i || categoryOf(b) != category {
			continue
		}
		other, _ := b.Extra["group"].(string)
		same := group != "" && group == other
		if !same && !under(a.ID, b.ID) && !under(b.ID, a.ID) && parent(a.ID) != parent(b.ID) {
			continue
		}
		segments := strings.Split(b.ID, "/")
		shared := common(a.ID, b.ID)
		named := 0
		if segments[len(segments)-1] == category {
			named = 1
		}
		grouped := 0
		if same {
			grouped = 1
		}
		rank := [4]int{shared, named, -(len(segments) - shared), grouped}
		if best < 0 || slices.Compare(rank[:], bestRank[:]) > 0 {
			best, bestRank = j, rank
		}
	}
	return best
}

// under reports whether id b is a child path of a.
func under(a, b string) bool { return strings.HasPrefix(b, a+"/") }

// parent returns the endpoint ID without its final path segment.
func parent(id string) string {
	if i := strings.LastIndex(id, "/"); i >= 0 {
		return id[:i]
	}
	return ""
}

// common returns the number of shared leading path segments between two IDs.
func common(a, b string) int {
	x, y := strings.Split(a, "/"), strings.Split(b, "/")
	n := 0
	for n < len(x) && n < len(y) && x[n] == y[n] {
		n++
	}
	return n
}

// pricedAt fetches and attaches pricing from platform to rows when a FAL API key is available.
func pricedAt(ctx context.Context, cfg *config.Config, platform string, rows []generation.Model) {
	if key(cfg) == "" {
		return
	}
	at := map[string]int{}
	for i, m := range rows {
		at[m.ID] = i
	}
	for start := 0; start < len(rows); start += priceBatch {
		query := url.Values{}
		for _, m := range rows[start:min(start+priceBatch, len(rows))] {
			query.Add("endpoint_id", m.ID)
		}
		address := platform + "/models/pricing?" + query.Encode()
		reply, err := generation.Get(ctx, cfg.Getenv, address, headers(cfg), listWait)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to fetch FAL prices, omitting pricing")
			return
		}
		prices, ok := reply["prices"].([]any)
		if !ok {
			_ = listing.Unexpected("FAL pricing", address, reply)
			return
		}
		for _, raw := range prices {
			entry := generation.Object(raw)
			i, ok := at[generation.Text(entry, "endpoint_id")]
			amount, priced := shape.Number(entry["unit_price"])
			if ok && priced {
				rows[i].Price = priceText(amount, generation.Text(entry, "unit"), generation.Text(entry, "currency"))
			}
		}
	}
}

// priceText formats a unit price for display (for example, "$0.03 per image").
func priceText(amount float64, unit, currency string) string {
	value := strconv.FormatFloat(amount, 'f', -1, 64)
	switch strings.ToUpper(currency) {
	case "", "USD":
		value = "$" + value
	default:
		value += " " + strings.ToUpper(currency)
	}
	if unit = strings.TrimSpace(unit); unit == "" {
		return value
	}
	if !strings.ContainsAny(unit, " 0123456789") && len(unit) > 3 && strings.HasSuffix(unit, "s") && !strings.HasSuffix(unit, "ss") {
		unit = strings.TrimSuffix(unit, "s")
	}
	return value + " per " + unit
}

// inputOf loads and caches the request schema for endpoint id.
func inputOf(ctx context.Context, cfg *config.Config, id string) shape.Input {
	return shape.Read(generation.Schema(ctx, cfg, falconfig.Name, id, []string{falconfig.Platform}, func(ctx context.Context) (map[string]any, error) {
		return readSchema(ctx, cfg, id)
	}))
}

// readSchema fetches the OpenAPI schema from the Platform API or queue OpenAPI endpoint and resolves references.
func readSchema(ctx context.Context, cfg *config.Config, id string) (map[string]any, error) {
	address := falconfig.Platform + "/models?" + url.Values{"endpoint_id": {id}, "expand": {"openapi-3.0"}}.Encode()
	var document map[string]any
	if reply, err := generation.Get(ctx, cfg.Getenv, address, headers(cfg), listWait); err == nil {
		for _, raw := range items(reply, "models") {
			if entry := generation.Object(raw); generation.Text(entry, "endpoint_id") == id {
				document = generation.Object(entry["openapi"])
			}
		}
	}
	if document == nil {
		address = falconfig.Schemas + "?" + url.Values{"endpoint_id": {id}}.Encode()
		reply, err := generation.Get(ctx, cfg.Getenv, address, nil, listWait)
		if err != nil {
			return nil, err
		}
		document = reply
	}
	input := shape.Resolved(requestSchema(document, id), document)
	if !shape.Read(input).Known() {
		return nil, listing.Unexpected("FAL", address, document)
	}
	return input, nil
}

// requestSchema extracts the JSON request body schema from an OpenAPI document, or returns nil if absent.
func requestSchema(document map[string]any, id string) map[string]any {
	paths := generation.Object(document["paths"])
	candidates := []string{"/" + id}
	for _, path := range sortedKeys(paths) {
		if path != "/"+id {
			candidates = append(candidates, path)
		}
	}
	for _, path := range candidates {
		post := generation.Object(generation.Object(paths[path])["post"])
		content := generation.Object(generation.Object(post["requestBody"])["content"])
		if schema := generation.Object(generation.Object(content["application/json"])["schema"]); schema != nil {
			return schema
		}
	}
	return nil
}

// items returns a slice under key in an object, or nil if absent.
func items(value any, key string) []any {
	list, _ := generation.Object(value)[key].([]any)
	return list
}

func sortedKeys(object map[string]any) []string {
	out := make([]string, 0, len(object))
	for name := range object {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// kept returns an already-canceled context so schema and listing lookups read only from cache.
func kept() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// described populates schema-derived facts for the specified model IDs from cache without network calls.
func described(cfg *config.Config, rows []generation.Model, ids ...string) []generation.Model {
	ctx := kept()
	for i := range rows {
		if slices.Contains(ids, rows[i].ID) {
			inputOf(ctx, cfg, rows[i].ID).Fill(&rows[i])
		}
		rows[i].Schema = nil
	}
	return rows
}

// inUse returns the configured or default model ID and its paired endpoint IDs.
func inUse(cfg *config.Config, kind generation.Kind, rows []generation.Model) []string {
	setting := falconfig.Model
	if kind == generation.Video {
		setting = falconfig.VideoModel
	}
	id := strings.TrimSpace(cfg.GetString(setting))
	if id == "" {
		if m, ok := generation.FirstModel(rows, fromText(kind)); ok {
			id = m.ID
		}
	}
	m := lookup(rows, id)
	return slices.DeleteFunc([]string{m.ID, m.Edit, m.Image, textOf(m)}, func(id string) bool { return id == "" })
}

// lookup returns the matching model in rows, or a minimal model containing only id.
func lookup(rows []generation.Model, id string) generation.Model {
	if m, ok := generation.FindModel(rows, id); ok {
		return m
	}
	return generation.Model{ID: id}
}

// upscalerOf returns the configured upscaler or the first listed upscaler with a schema accepting kind and a factor.
func upscalerOf(ctx context.Context, cfg *config.Config, kind generation.Kind) (generation.Model, shape.Input, bool) {
	setting := falconfig.UpscaleModel
	if kind == generation.Video {
		setting = falconfig.VideoUpscaleModel
	}
	rows, err := generation.Listed(ctx, cfg, upscalerList(cfg, kind), false)
	if id := strings.TrimSpace(cfg.GetString(setting)); id != "" {
		return lookup(rows, id), inputOf(ctx, cfg, id), true
	}
	if err != nil {
		log.Debug().Err(err).Str("kind", string(kind)).Msg("FAL's upscalers could not be listed")
	}
	probed := 0
	for _, pass := range []bool{false, true} {
		for _, m := range rows {
			if m.Deprecated != pass || probed >= upscalerProbes {
				continue
			}
			probed++
			if in := inputOf(ctx, cfg, m.ID); in.Upscales(kind) {
				return m, in, true
			}
		}
	}
	return generation.Model{}, shape.Input{}, false
}

// upscalerNames returns cached upscaler options for kind's upscale model setting.
func upscalerNames(values *config.Config, kind string) []config.Option {
	rows, _ := generation.Listed(kept(), values, upscalerList(values, generation.Kind(kind)), false)
	out := make([]config.Option, 0, len(rows))
	for _, m := range rows {
		out = append(out, config.Option{Value: m.ID, Title: cmpText(m.Title, m.ID), About: m.Price})
	}
	return out
}

func cmpText(first, second string) string {
	if strings.TrimSpace(first) != "" {
		return first
	}
	return second
}

// chosenModel returns the requested or configured model (or default text-to-media model) and the full listing.
func chosenModel(ctx context.Context, cfg *config.Config, kind generation.Kind, asked string) (generation.Model, []generation.Model, error) {
	list := modelList(cfg, kind)
	setting := falconfig.Model
	if kind == generation.Video {
		setting = falconfig.VideoModel
	}
	id := strings.TrimSpace(asked)
	if id == "" {
		var err error
		if id, err = generation.Choose(ctx, cfg, setting, list, fromText(kind)); err != nil {
			return generation.Model{}, nil, err
		}
	}
	rows, err := generation.Listed(ctx, cfg, list, false)
	if err != nil {
		log.Debug().Err(err).Str("kind", string(kind)).Msg("Failed to list FAL models, using configured model ID")
	}
	return lookup(rows, id), rows, nil
}

// fromText returns a predicate matching text-to-media models.
func fromText(kind generation.Kind) func(generation.Model) bool {
	text, _ := categories(kind)
	return func(m generation.Model) bool { return categoryOf(m) == text }
}

// endpointFor resolves the target endpoint for the request inputs, or returns a user-facing error explaining the mismatch.
func endpointFor(ctx context.Context, cfg *config.Config, rows []generation.Model, m generation.Model, kind generation.Kind, pictures bool) (generation.Model, string) {
	in := inputOf(ctx, cfg, m.ID)
	partner := m.Edit
	if kind == generation.Video {
		partner = m.Image
	}
	title := cmpText(m.Title, m.ID)
	if pictures {
		if partner != "" {
			return lookup(rows, partner), ""
		}
		if !in.Known() || in.Edits() {
			return m, ""
		}
		if kind == generation.Video {
			return generation.Model{}, fmt.Sprintf("%s does not support image-to-video. Omit image_url for text-to-video, or select a "+
				"FAL model that animates images with /videos.", title)
		}
		return generation.Model{}, fmt.Sprintf("%s does not support image editing. Omit image_url for text-to-image, or select a FAL model "+
			"that edits images with /images.", title)
	}
	ask := shape.Ask{Prompt: "-", Shape: generation.DefaultAspect}
	if kind == generation.Video {
		ask = shape.Ask{Prompt: "-", Ratio: generation.DefaultVideoAspect}
	}
	if in.Fits(ask) {
		return m, ""
	}
	if text := textOf(m); text != "" {
		return lookup(rows, text), ""
	}
	return generation.Model{}, fmt.Sprintf("%s requires a source image. Pass image_url, or select a text-based FAL model with /%s.",
		title, map[generation.Kind]string{generation.Image: "images", generation.Video: "videos"}[kind])
}
