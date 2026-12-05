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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	falconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/fal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/generate/shape"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
)

// FAL's categories, as its Platform API files endpoints under them and takes them as a filter.
const (
	textToImage  = "text-to-image"
	imageToImage = "image-to-image"
	textToVideo  = "text-to-video"
	imageToVideo = "image-to-video"
	videoToVideo = "video-to-video"
)

// upscaleSearch is the word FAL's model search is given to find the upscalers among a category's endpoints. Each one found is then kept
// only when its schema takes a picture or a video and a factor.
const upscaleSearch = "upscale"

const (
	// listWait is the time limit for one read of FAL's Platform API.
	listWait = 60 * time.Second
	// pageSize is how many endpoints one listing page asks for, and maxPages how many pages one listing reads at most.
	pageSize = 100
	maxPages = 60
	// priceBatch is how many endpoints one pricing read asks about.
	priceBatch = 50
	// upscalerProbes is how many listed upscalers have their schemas read, in FAL's order, to find the first that takes a factor.
	upscalerProbes = 8
	// takesWait is the time limit for reading the current model's request facts, for callers without a context.
	takesWait = 30 * time.Second
)

// headers returns a Platform API read's headers: the key when it is set. FAL also lists its models without a key, at a lower rate.
func headers(cfg *config.Config) map[string]string {
	out := map[string]string{"Accept": "application/json"}
	if k := key(cfg); k != "" {
		out["Authorization"] = "Key " + k
	}
	return out
}

// categories returns the kind's category for endpoints that work from text, and its category for endpoints that work from a picture.
func categories(kind generation.Kind) (string, string) {
	if kind == generation.Video {
		return textToVideo, imageToVideo
	}
	return textToImage, imageToImage
}

// modelList returns FAL's endpoint list for the kind.
func modelList(cfg *config.Config, kind generation.Kind) generation.Listing {
	return generation.Listing{Service: falconfig.Name, Name: string(kind), Source: []string{falconfig.Platform, key(cfg)},
		Read: func(ctx context.Context) ([]generation.Model, error) {
			text, image := categories(kind)
			return readModels(ctx, cfg, kind, url.Values{"category": {text}}, url.Values{"category": {image}})
		}}
}

// upscalerList returns FAL's upscaler list for the kind: the search results for upscale among the endpoints that work on a picture or on
// a video.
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

// readModels reads every endpoint the queries list, pairs the ones that work from text with the ones that work from a picture, and adds
// their prices.
func readModels(ctx context.Context, cfg *config.Config, kind generation.Kind, queries ...url.Values) ([]generation.Model, error) {
	var rows []generation.Model
	for _, query := range queries {
		entries, err := pages(ctx, cfg, query)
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
	priced(ctx, cfg, rows)
	return rows, nil
}

// pages reads every page for a listing query, following FAL's cursor.
func pages(ctx context.Context, cfg *config.Config, query url.Values) ([]map[string]any, error) {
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
		address := falconfig.Platform + "/models?" + asked.Encode()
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
	log.Debug().Str("query", query.Encode()).Msg("A FAL model listing reached its page limit, so its last endpoints are not listed")
	return out, nil
}

// row returns a listing entry's model. It returns false when the entry does not have an endpoint id.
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

// categoryOf returns the model's category in FAL's listing. It is empty when FAL did not list the model.
func categoryOf(m generation.Model) string {
	category, _ := m.Extra["category"].(string)
	return category
}

// textOf returns the endpoint that works from text paired with a model that works from a picture, empty when there is none.
func textOf(m generation.Model) string {
	text, _ := m.Extra["text"].(string)
	return text
}

// paired links each endpoint that works from text with the endpoint that does the same from a picture, and back, and says what each makes
// its output from. Two endpoints pair when FAL files them in the same group, or when one's id sits under the other's or beside it, the
// closest pair in id winning.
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

// partner returns the index of the endpoint in the other category that pairs with the endpoint at i, -1 when none does.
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

// under reports whether the id b sits under the id a.
func under(a, b string) bool { return strings.HasPrefix(b, a+"/") }

// parent returns the id without its last part.
func parent(id string) string {
	if i := strings.LastIndex(id, "/"); i >= 0 {
		return id[:i]
	}
	return ""
}

// common returns how many leading parts the two ids share.
func common(a, b string) int {
	x, y := strings.Split(a, "/"), strings.Split(b, "/")
	n := 0
	for n < len(x) && n < len(y) && x[n] == y[n] {
		n++
	}
	return n
}

// priced adds the prices FAL's pricing endpoint states for the endpoints. Prices need a key, so without one the rows stay unpriced.
func priced(ctx context.Context, cfg *config.Config, rows []generation.Model) {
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
		address := falconfig.Platform + "/models/pricing?" + query.Encode()
		reply, err := generation.Get(ctx, cfg.Getenv, address, headers(cfg), listWait)
		if err != nil {
			log.Debug().Err(err).Msg("FAL prices could not be read, so its models are shown without prices")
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

// priceText writes a price for a person, such as $0.03 per image.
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

// inputOf returns the request schema FAL publishes for the endpoint, kept in the profile's cache folder.
func inputOf(ctx context.Context, cfg *config.Config, id string) shape.Input {
	return shape.Read(generation.Schema(ctx, cfg, falconfig.Name, id, []string{falconfig.Platform}, func(ctx context.Context) (map[string]any, error) {
		return readSchema(ctx, cfg, id)
	}))
}

// readSchema reads the endpoint's OpenAPI document, from the Platform API and otherwise from FAL's queue documents, and returns its request
// schema with its references put in place.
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

// requestSchema returns an OpenAPI document's JSON request body schema for the endpoint's submit. It is nil when the document does not
// have it.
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

// items returns an object's list under the key. It is nil when the key does not hold a list.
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

// kept returns a context that is already done, so a listing or a schema read through it gives the copy in the profile's cache folder and
// never asks FAL.
func kept() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// described fills the request facts for the rows with the given ids from their cached schemas, without asking FAL. Only those rows are
// read, because each read opens the cache file. The schemas themselves are left out, because the pickers do not show them.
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

// inUse returns the ids for the setting's model, otherwise the default model, and for its partners. The pickers and the tools describe
// these rows in full.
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

// lookup returns the listed model with the id. For an unlisted id it returns a model with only the id.
func lookup(rows []generation.Model, id string) generation.Model {
	if m, ok := generation.FindModel(rows, id); ok {
		return m
	}
	return generation.Model{ID: id}
}

// upscalerOf returns the kind's upscaler and its schema: the setting's upscaler, otherwise the first listed endpoint with an upscaler
// schema. It returns false when FAL does not list an upscaler.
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

// upscalerNames returns the kind's upscalers from FAL's last saved listing, for the upscale model settings.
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

// chosenModel returns the call's model or the setting's model, otherwise the first listed model that works from text, and the listing.
// The error explains plainly why a model is unavailable.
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
		log.Debug().Err(err).Str("kind", string(kind)).Msg("FAL's models could not be listed, so the model is used as set")
	}
	return lookup(rows, id), rows, nil
}

// fromText returns a test for listed models that work from text. An empty model setting picks the first model that passes it.
func fromText(kind generation.Kind) func(generation.Model) bool {
	text, _ := categories(kind)
	return func(m generation.Model) bool { return categoryOf(m) == text }
}

// endpointFor returns the endpoint a call goes to: the model itself when its schema fits the call, otherwise its partner that works from a
// picture for a call with one, or from text for a call without. The reason a call can't be made when neither fits.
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
			return generation.Model{}, fmt.Sprintf("%s does not make videos from an image. Leave out image_url for text-to-video, or the user picks a "+
				"FAL model that animates images with /videos.", title)
		}
		return generation.Model{}, fmt.Sprintf("%s does not edit images. Leave out image_url for text-to-image, or the user picks a FAL model "+
			"that edits with /images.", title)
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
	return generation.Model{}, fmt.Sprintf("%s needs a source image. Pass image_url, or the user picks a FAL model that works from text with /%s.",
		title, map[generation.Kind]string{generation.Image: "images", generation.Video: "videos"}[kind])
}
