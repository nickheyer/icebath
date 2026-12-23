package generation

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/speech/listing"
)

// Listing describes a model catalog for an image or video service.
type Listing struct {
	// Service is the provider name.
	Service string
	// Name distinguishes lists for the same service (e.g., "image" or "video").
	Name string
	// Source specifies cache-key inputs such as endpoint URL and API key (hashed).
	Source []string
	// Read fetches models from the service, or nil if the service relies on learned refusals.
	Read func(ctx context.Context) ([]Model, error)
	// Fresh is the cache TTL, defaulting to 24 hours when zero.
	Fresh time.Duration
}

func (l Listing) key() string { return listing.Key(l.Service, l.Name, l.Source...) }

var (
	modelStore    = &listing.Store[Model]{File: "generation_listings.json"}
	learnedModels = listing.Learned[Model]{File: "generation_learned.json"}
	schemaStore   = &listing.Store[map[string]any]{File: "generation_schemas.json"}
)

// Listed returns cached or freshly fetched models for l, merged with learned refusals and job timings.
func Listed(ctx context.Context, cfg *config.Config, l Listing, refresh bool) ([]Model, error) {
	models, err := modelStore.Get(ctx, cfg, l.key(), l.Fresh, refresh, l.Read)
	all := learnedModels.All(cfg)
	out := make([]Model, len(models))
	for i, model := range models {
		out[i] = known(all[l.Service+"\x00"+model.ID], model)
	}
	return out, err
}

// Known enriches model with learned refusals and job timings for service.
func Known(cfg *config.Config, service string, model Model) Model {
	return known(Learned(cfg, service, model.ID), model)
}

// known merges learned metadata into model.
func known(learned Model, model Model) Model {
	model.Refused = learned.Refused
	model.Took = learned.Took
	if model.Speed == "" {
		model.Speed = Speed(learned.Took)
	}
	if len(learned.Aspects) > 0 {
		model.Aspects = learned.Aspects
	}
	if len(learned.Resolutions) > 0 {
		model.Resolutions = learned.Resolutions
	}
	if len(learned.Sizes) > 0 {
		model.Sizes = learned.Sizes
	}
	if len(learned.Durations) > 0 {
		model.Durations = learned.Durations
	}
	if len(learned.Qualities) > 0 {
		model.Qualities = learned.Qualities
	}
	model.Kind = cmp.Or(model.Kind, learned.Kind)
	if len(model.Inputs) == 0 {
		model.Inputs = learned.Inputs
	}
	for key, value := range learned.Extra {
		if model.Extra == nil {
			model.Extra = map[string]any{}
		}
		model.Extra[key] = value
	}
	model.References = cmp.Or(learned.References, model.References)
	model.Prompt = cmp.Or(learned.Prompt, model.Prompt)
	model.MinDuration, model.MaxDuration = cmp.Or(learned.MinDuration, model.MinDuration), cmp.Or(learned.MaxDuration, model.MaxDuration)
	return model
}

// Taught stores model IDs learned from an API refusal error, preserving existing metadata.
func Taught(cfg *config.Config, l Listing, kind Kind, values []string) {
	if len(values) == 0 {
		return
	}
	old, _, _ := modelStore.Kept(cfg, l.key())
	models := make([]Model, 0, len(values))
	for _, value := range values {
		model, ok := FindModel(old, value)
		if !ok {
			model = Model{ID: value, Kind: kind}
		}
		models = append(models, model)
	}
	modelStore.Put(cfg, l.key(), models, l.Read == nil)
}

// Learned returns learned metadata (refusals and job timings) for service and model.
func Learned(cfg *config.Config, service, model string) Model {
	return learnedModels.Get(cfg, service+"\x00"+model)
}

// Learn updates learned metadata for service and model.
func Learn(cfg *config.Config, service, model string, change func(learned *Model)) {
	learnedModels.Update(cfg, service+"\x00"+model, func(learned *Model) {
		learned.ID = model
		change(learned)
	})
}

// Refuse records a field refusal remedy for model (empty remedy omits the field on future requests).
func Refuse(cfg *config.Config, service, model, field, remedy string) {
	Learn(cfg, service, model, func(learned *Model) {
		if learned.Refused == nil {
			learned.Refused = map[string]string{}
		}
		learned.Refused[field] = remedy
	})
}

// tookKept is the maximum number of job durations retained per model.
const tookKept = 10

// Timed records a job duration for service and model.
func Timed(cfg *config.Config, service, model string, took time.Duration) {
	if model == "" || took <= 0 {
		return
	}
	Learn(cfg, service, model, func(learned *Model) {
		learned.Took = append(learned.Took, math.Round(took.Seconds()*10)/10)
		if len(learned.Took) > tookKept {
			learned.Took = learned.Took[len(learned.Took)-tookKept:]
		}
	})
}

// Speed formats the median recorded job duration for display, or returns empty if none exist.
func Speed(took []float64) string {
	if len(took) == 0 {
		return ""
	}
	sorted := slices.Sorted(slices.Values(took))
	median := sorted[len(sorted)/2]
	if median < 90 {
		return fmt.Sprintf("About %d seconds here", int(math.Max(1, math.Round(median))))
	}
	return fmt.Sprintf("About %d minutes here", int(math.Round(median/60)))
}

// FindModel finds a model by exact ID or case-insensitive fallback.
func FindModel(models []Model, id string) (Model, bool) {
	for _, model := range models {
		if model.ID == id {
			return model, true
		}
	}
	for _, model := range models {
		if strings.EqualFold(model.ID, id) {
			return model, true
		}
	}
	return Model{}, false
}

// FirstModel returns the first model matching fits, preferring non-deprecated defaults, then non-deprecated models.
func FirstModel(models []Model, fits func(Model) bool) (Model, bool) {
	ok := func(model Model) bool { return model.ID != "" && (fits == nil || fits(model)) }
	for _, pass := range []func(Model) bool{
		func(model Model) bool { return model.Default && !model.Deprecated },
		func(model Model) bool { return !model.Deprecated },
		func(Model) bool { return true },
	} {
		for _, model := range models {
			if ok(model) && pass(model) {
				return model, true
			}
		}
	}
	return Model{}, false
}

// Choose returns the configured model ID, or the first listed model matching fits.
func Choose(ctx context.Context, cfg *config.Config, setting string, l Listing, fits func(Model) bool) (string, error) {
	if value := strings.TrimSpace(cfg.GetString(setting)); value != "" {
		return value, nil
	}
	models, err := Listed(ctx, cfg, l, false)
	if model, ok := FirstModel(models, fits); ok {
		return model.ID, nil
	}
	title := setting
	if _, declared, ok := cfg.Setting(setting); ok && declared.Title != "" {
		title = declared.Title + " (" + setting + ")"
	}
	switch {
	case errors.Is(err, listing.ErrNone):
		return "", fmt.Errorf("No %s model is configured, and %s does not publish a model list. Set %s.", l.Name, l.Service, title)
	case err != nil:
		return "", fmt.Errorf("No %s model is configured, and the %s model list could not be read: %v. Set %s.", l.Name, l.Service, err, title)
	}
	return "", fmt.Errorf("No %s model is configured, and %s has no matching model. Set %s.", l.Name, l.Service, title)
}

// Default returns the fallback model ID that Choose would select, or an empty string if none match.
func Default(ctx context.Context, cfg *config.Config, l Listing, fits func(Model) bool) string {
	models, _ := Listed(ctx, cfg, l, false)
	model, _ := FirstModel(models, fits)
	return model.ID
}

// Schema returns and caches the published input schema for model for 24 hours, or nil on error.
func Schema(ctx context.Context, cfg *config.Config, service, model string, source []string, read func(ctx context.Context) (map[string]any, error)) map[string]any {
	key := listing.Key(service, "schema:"+model, source...)
	schemas, err := schemaStore.Get(ctx, cfg, key, 0, false, func(ctx context.Context) ([]map[string]any, error) {
		schema, err := read(ctx)
		if err != nil || schema == nil {
			return nil, cmp.Or(err, errors.New("service published no schema"))
		}
		return []map[string]any{schema}, nil
	})
	if err != nil || len(schemas) == 0 {
		return nil
	}
	return schemas[0]
}

// Refused parses a 4xx API failure into a refusal summary.
func Refused(failure *Failure) (listing.Refusal, bool) {
	if failure == nil || failure.Status < 400 || failure.Status >= 500 {
		return listing.Refusal{}, false
	}
	return listing.Read(failure.Status, failure.Message), true
}

// Size returns the closest matching WxH size from accepted for aspect, or a ~1MP default.
func Size(aspect string, accepted []string) string {
	want := map[string]float64{"landscape": 1.5, "square": 1, "portrait": 2.0 / 3}[aspect]
	if want == 0 {
		want = 1
	}
	best, gap := "", math.Inf(1)
	for _, size := range accepted {
		w, h, ok := dimensions(size)
		if !ok {
			continue
		}
		if d := math.Abs(math.Log(float64(w) / float64(h) / want)); d < gap {
			best, gap = size, d
		}
	}
	if best != "" {
		return best
	}
	switch aspect {
	case "landscape":
		return "1536x1024"
	case "portrait":
		return "1024x1536"
	}
	return "1024x1024"
}

// dimensions parses a "WxH" size string.
func dimensions(size string) (int, int, bool) {
	w, h, ok := strings.Cut(strings.ToLower(strings.TrimSpace(size)), "x")
	if !ok {
		return 0, 0, false
	}
	width, err1 := strconv.Atoi(w)
	height, err2 := strconv.Atoi(h)
	if err1 != nil || err2 != nil || width <= 0 || height <= 0 {
		return 0, 0, false
	}
	return width, height, true
}

// Nearest returns asked if present in listed, the closest aspect ratio if applicable, or the first item.
func Nearest(asked string, listed []string) string {
	if len(listed) == 0 {
		return ""
	}
	if slices.Contains(listed, asked) {
		return asked
	}
	ratio := func(text string) (float64, bool) {
		a, b, ok := strings.Cut(text, ":")
		x, err1 := strconv.ParseFloat(a, 64)
		y, err2 := strconv.ParseFloat(b, 64)
		return x / y, ok && err1 == nil && err2 == nil && y > 0 && x > 0
	}
	want, ok := ratio(asked)
	if !ok {
		return listed[0]
	}
	best, gap := listed[0], math.Inf(1)
	for _, value := range listed {
		if r, ok := ratio(value); ok {
			if d := math.Abs(math.Log(r / want)); d < gap {
				best, gap = value, d
			}
		}
	}
	return best
}
