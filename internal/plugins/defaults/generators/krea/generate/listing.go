package generate

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	kreaconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/krea/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/generate/shape"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// The tags Krea's API document files its endpoints under, which sort them into the lists below.
var (
	imageTags        = []string{"Krea", "Image"}
	imageEnhanceTags = []string{"Image Enhance"}
	videoTags        = []string{"Video"}
	videoEnhanceTags = []string{"Video Enhance"}
)

const (
	// documentWait is the time limit for reading Krea's API document, and documentKept how long one read serves every list read from it.
	documentWait = 90 * time.Second
	documentKept = 5 * time.Minute
	// documentMost is the most bytes of the API document read.
	documentMost = 64 << 20
	// takesWait is the time limit for reading the current model's request facts, for callers without a context.
	takesWait = 30 * time.Second
)

// document is Krea's OpenAPI document as read: its operations by path, in the document's order.
type document struct {
	paths map[string]any
	order []string
	whole map[string]any
}

// documents keeps the API document's last read, so concurrent list reads share one document read.
var documents = &generation.Catalogs[*document]{Retry: generation.Retry}

// readDocument returns Krea's API document. One read serves every list read within a few minutes.
func readDocument(ctx context.Context, cfg *config.Config) (*document, error) {
	address := kreaconfig.BaseURL + kreaconfig.Document
	var failure error
	doc := documents.Get(ctx, address, documentKept, func(ctx context.Context) (*document, bool) {
		read, err := fetchDocument(ctx, cfg.Getenv, address)
		failure = err
		return read, err == nil
	})
	if doc == nil {
		return nil, cmp.Or(failure, errors.New("Krea's API document could not be read"))
	}
	return doc, nil
}

// fetchDocument reads the API document at the address through the environment's proxy.
func fetchDocument(ctx context.Context, env httpx.Env, address string) (*document, error) {
	ctx, cancel := context.WithTimeout(ctx, documentWait)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", agent)
	request.Header.Set("Accept", "application/json")
	response, err := httpx.Client(env, documentWait).Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, documentMost))
	if err != nil {
		return nil, err
	}
	if response.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", response.StatusCode, strings.TrimSpace(string(raw[:min(len(raw), 500)])))
	}
	var whole map[string]any
	if err := json.Unmarshal(raw, &whole); err != nil {
		return nil, err
	}
	paths := generation.Object(whole["paths"])
	if paths == nil {
		return nil, listing.Unexpected("Krea", address, whole)
	}
	order := pathOrder(raw)
	for _, path := range sortedKeys(paths) {
		if !slices.Contains(order, path) {
			order = append(order, path)
		}
	}
	return &document{paths: paths, order: order, whole: whole}, nil
}

// pathOrder returns the document's paths in the order the document writes them, nil when they can't be read in order.
func pathOrder(raw []byte) []string {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil
	}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil
		}
		if name, _ := token.(string); name != "paths" {
			var skipped json.RawMessage
			if decoder.Decode(&skipped) != nil {
				return nil
			}
			continue
		}
		if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
			return nil
		}
		var out []string
		for decoder.More() {
			token, err := decoder.Token()
			if err != nil {
				return out
			}
			path, _ := token.(string)
			out = append(out, path)
			var skipped json.RawMessage
			if decoder.Decode(&skipped) != nil {
				return out
			}
		}
		return out
	}
	return nil
}

func sortedKeys(object map[string]any) []string {
	out := make([]string, 0, len(object))
	for name := range object {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// modelList returns Krea's endpoint list for the tags, each endpoint a model with the given kind.
func modelList(cfg *config.Config, name string, kind generation.Kind, tags []string) generation.Listing {
	return generation.Listing{Service: kreaconfig.Name, Name: name, Source: []string{kreaconfig.BaseURL + kreaconfig.Document},
		Read: func(ctx context.Context) ([]generation.Model, error) {
			doc, err := readDocument(ctx, cfg)
			if err != nil {
				return nil, err
			}
			return doc.models(kind, tags), nil
		}}
}

func imageList(cfg *config.Config) generation.Listing {
	return modelList(cfg, "image", generation.Image, imageTags)
}

func videoList(cfg *config.Config) generation.Listing {
	return modelList(cfg, "video", generation.Video, videoTags)
}

func enhancerList(cfg *config.Config, kind generation.Kind) generation.Listing {
	if kind == generation.Video {
		return modelList(cfg, "video-enhance", generation.Video, videoEnhanceTags)
	}
	return modelList(cfg, "image-enhance", generation.Image, imageEnhanceTags)
}

// models returns the document's POST operations filed under any of the tags, each a model with the request schema, the facts and the
// price the document states. A path that endpoint refuses is left out, so no picker lists it and no setting falls back to it.
func (d *document) models(kind generation.Kind, tags []string) []generation.Model {
	var out []generation.Model
	for _, path := range d.order {
		if _, ok := endpoint(kreaconfig.BaseURL, path); !ok {
			continue
		}
		operation := generation.Object(generation.Object(d.paths[path])["post"])
		if operation == nil || !slices.ContainsFunc(texts(operation["tags"]), func(tag string) bool { return slices.Contains(tags, tag) }) {
			continue
		}
		content := generation.Object(generation.Object(operation["requestBody"])["content"])
		input := shape.Read(shape.Resolved(generation.Object(generation.Object(content["application/json"])["schema"]), d.whole))
		m := generation.Model{ID: path, Title: generation.Text(operation, "summary"), Strengths: generation.Text(operation, "description"), Kind: kind,
			Price: priceOf(operation["x-krea-pricing"]), Extra: map[string]any{"tags": texts(operation["tags"])}}
		m.Deprecated, _ = operation["deprecated"].(bool)
		input.Fill(&m)
		m.Modalities = modalities(input, kind)
		out = append(out, m)
	}
	return out
}

// modalities returns a model's input types from its schema: text when a prompt alone fits the schema, image when it accepts a picture.
func modalities(in shape.Input, kind generation.Kind) []string {
	var out []string
	if in.Prompt() != "" && in.Fits(textAsk(kind)) {
		out = append(out, "text")
	}
	if in.Edits() {
		out = append(out, "image")
	}
	return out
}

// textAsk returns a text-only request for the kind.
func textAsk(kind generation.Kind) shape.Ask {
	if kind == generation.Video {
		return shape.Ask{Prompt: "-", Ratio: generation.DefaultVideoAspect}
	}
	return shape.Ask{Prompt: "-", Shape: generation.DefaultAspect}
}

// fromText returns a test for listed models that work from a prompt only. An empty model setting picks the first model that passes it.
func fromText(kind generation.Kind) func(generation.Model) bool {
	return func(m generation.Model) bool { return slices.Contains(m.Modalities, "text") }
}

// priceOf writes an endpoint's price from the document, such as $0.03 per request, or the range of its price points. It is empty when
// the document does not state a price.
func priceOf(raw any) string {
	pricing := generation.Object(raw)
	var amounts []float64
	for _, point := range items(pricing, "price_points") {
		if amount, ok := shape.Number(generation.Object(point)["amount"]); ok {
			amounts = append(amounts, amount)
		}
	}
	if len(amounts) == 0 {
		return ""
	}
	currency, unit := strings.ToUpper(generation.Text(pricing, "currency")), generation.Text(pricing, "unit")
	money := func(amount float64) string {
		text := strconv.FormatFloat(amount, 'f', -1, 64)
		if currency == "" || currency == "USD" {
			return "$" + text
		}
		return text + " " + currency
	}
	lo, hi := slices.Min(amounts), slices.Max(amounts)
	price := money(lo)
	if hi > lo {
		price = money(lo) + " to " + money(hi)
	}
	if unit != "" {
		price += " per " + unit
	}
	return price
}

// items returns an object's list under the key. It is nil when the key does not hold a list.
func items(value any, key string) []any {
	list, _ := generation.Object(value)[key].([]any)
	return list
}

// texts returns a list's texts.
func texts(value any) []string {
	list, _ := value.([]any)
	var out []string
	for _, item := range list {
		if text, ok := item.(string); ok && text != "" {
			out = append(out, text)
		}
	}
	return out
}

// kept returns a context that is already done, so a listing read through it gives the copy in the profile's cache folder and never asks
// Krea.
func kept() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// withoutSchemas returns the rows without their schemas, which the pickers do not show.
func withoutSchemas(rows []generation.Model) []generation.Model {
	for i := range rows {
		rows[i].Schema = nil
	}
	return rows
}

// chosenModel returns the call's model or the setting's model, otherwise the first listed model that works from a prompt only. An
// unlisted model is used as set, with an unknown schema. The error explains plainly why a model is unavailable.
func chosenModel(ctx context.Context, cfg *config.Config, kind generation.Kind, asked string) (generation.Model, error) {
	list, setting := imageList(cfg), kreaconfig.Model
	if kind == generation.Video {
		list, setting = videoList(cfg), kreaconfig.VideoModel
	}
	id := strings.TrimSpace(asked)
	if id == "" {
		var err error
		if id, err = generation.Choose(ctx, cfg, setting, list, fromText(kind)); err != nil {
			return generation.Model{}, err
		}
	}
	rows, err := generation.Listed(ctx, cfg, list, false)
	if err != nil {
		log.Debug().Err(err).Str("kind", string(kind)).Msg("Krea's models could not be listed, so the model is used as set")
	}
	if m, ok := generation.FindModel(rows, id); ok {
		return generation.Known(cfg, kreaconfig.Name, m), nil
	}
	return generation.Known(cfg, kreaconfig.Name, generation.Model{ID: id, Kind: kind}), nil
}

// enhancerOf returns the kind's enhancer: the setting's enhancer, otherwise the first listed endpoint with an upscaler schema. It returns
// false when the document does not list an enhancer.
func enhancerOf(ctx context.Context, cfg *config.Config, kind generation.Kind) (generation.Model, bool) {
	setting := kreaconfig.UpscaleModel
	if kind == generation.Video {
		setting = kreaconfig.VideoUpscaleModel
	}
	rows, err := generation.Listed(ctx, cfg, enhancerList(cfg, kind), false)
	if id := strings.TrimSpace(cfg.GetString(setting)); id != "" {
		m, ok := generation.FindModel(rows, id)
		if !ok {
			m = generation.Model{ID: id, Kind: kind}
		}
		return generation.Known(cfg, kreaconfig.Name, m), true
	}
	if err != nil {
		log.Debug().Err(err).Str("kind", string(kind)).Msg("Krea's enhancers could not be listed")
	}
	for _, pass := range []bool{false, true} {
		for _, m := range rows {
			if m.Deprecated == pass && shape.Read(m.Schema).Upscales(kind) {
				return generation.Known(cfg, kreaconfig.Name, m), true
			}
		}
	}
	return generation.Model{}, false
}

// enhancerNames returns the kind's enhancers from the saved copy of Krea's document, for the upscale model settings.
func enhancerNames(values *config.Config, kind string) []config.Option {
	rows, _ := generation.Listed(kept(), values, enhancerList(values, generation.Kind(kind)), false)
	out := make([]config.Option, 0, len(rows))
	for _, m := range rows {
		out = append(out, config.Option{Value: m.ID, Title: cmp.Or(m.Title, m.ID), About: m.Price})
	}
	return out
}
