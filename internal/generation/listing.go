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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
)

// Listing names one list of models that an image or video service offers and how to read it.
type Listing struct {
	// Service is the service's name.
	Service string
	// Name tells the service's lists apart, such as image or video.
	Name string
	// Source is what the list depends on besides the service, such as the address and the key it is read with. Only a digest is kept.
	Source []string
	// Read asks the service for the list. An unexpected reply shape is logged and gives an error, never a guess. nil for a service that
	// has no listing endpoint: its list is what its refusals taught.
	Read func(ctx context.Context) ([]Model, error)
	// Fresh is how long a read stands before the service is asked again, a day when zero.
	Fresh time.Duration
}

func (l Listing) key() string { return listing.Key(l.Service, l.Name, l.Source...) }

var (
	modelStore    = &listing.Store[Model]{File: "generation_listings.json"}
	learnedModels = listing.Learned[Model]{File: "generation_learned.json"}
	schemaStore   = &listing.Store[map[string]any]{File: "generation_schemas.json"}
)

// Listed returns the list: a copy kept in the profile's cache folder while it is fresh, otherwise a new read of the service, which is then
// kept. A read that fails leaves the kept copy in use. Each model carries what the service's refusals and the profile's past jobs taught
// about it. refresh asks the service now.
func Listed(ctx context.Context, cfg *config.Config, l Listing, refresh bool) ([]Model, error) {
	models, err := modelStore.Get(ctx, cfg, l.key(), l.Fresh, refresh, l.Read)
	all := learnedModels.All(cfg)
	out := make([]Model, len(models))
	for i, model := range models {
		out[i] = known(all[l.Service+"\x00"+model.ID], model)
	}
	return out, err
}

// Known returns the model with what the service's refusals and the profile's past jobs taught about it filled in.
func Known(cfg *config.Config, service string, model Model) Model {
	return known(Learned(cfg, service, model.ID), model)
}

// known returns the model with what was learned about it filled in.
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

// Taught keeps the values that a refusal listed as accepted models as the service's list, each with what the kept list already stated.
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

// Learned returns what the service's replies, its refusals and the profile's past jobs taught about the model.
func Learned(cfg *config.Config, service, model string) Model {
	return learnedModels.Get(cfg, service+"\x00"+model)
}

// Learn records what a reply or a refusal of the service taught about the model. change gets what was learned so far and edits it.
func Learn(cfg *config.Config, service, model string, change func(learned *Model)) {
	learnedModels.Update(cfg, service+"\x00"+model, func(learned *Model) {
		learned.ID = model
		change(learned)
	})
}

// Refuse records that the service refused a request field for the model, and the value or the field to send in its place. An empty remedy
// leaves the field out of the next request.
func Refuse(cfg *config.Config, service, model, field, remedy string) {
	Learn(cfg, service, model, func(learned *Model) {
		if learned.Refused == nil {
			learned.Refused = map[string]string{}
		}
		learned.Refused[field] = remedy
	})
}

// tookKept is how many past job times a model keeps.
const tookKept = 10

// Timed records how long one job of the model took on this profile, which the pickers show as its speed.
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

// Speed returns the median of past job times as a picker shows it, empty when no job was timed.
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

// FindModel returns the model with the id, matched exactly and then without regard to case.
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

// FirstModel returns the first model that fits, in the service's order: models it marks as its default first, then those that are not
// deprecated, then the rest. fits nil fits every model.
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

// Choose returns the model the setting names, otherwise the first listed model that fits the request, in the service's order. With an
// empty setting and no model that fits, the error says so plainly and names the setting to fill.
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
		return "", fmt.Errorf("No %s model is set, and %s does not publish a list of its models. Set %s.", l.Name, l.Service, title)
	case err != nil:
		return "", fmt.Errorf("No %s model is set, and the %s model list could not be read: %v. Set %s.", l.Name, l.Service, err, title)
	}
	return "", fmt.Errorf("No %s model is set, and %s lists none that fits. Set %s.", l.Name, l.Service, title)
}

// Default returns the id that Choose would take with the setting empty, for the pickers. Empty when the list has no model that fits.
func Default(ctx context.Context, cfg *config.Config, l Listing, fits func(Model) bool) string {
	models, _ := Listed(ctx, cfg, l, false)
	model, _ := FirstModel(models, fits)
	return model.ID
}

// Schema returns the request schema that the service publishes for a model, read by read and kept in the profile's cache folder for a
// day. nil when it could not be read.
func Schema(ctx context.Context, cfg *config.Config, service, model string, source []string, read func(ctx context.Context) (map[string]any, error)) map[string]any {
	key := listing.Key(service, "schema:"+model, source...)
	schemas, err := schemaStore.Get(ctx, cfg, key, 0, false, func(ctx context.Context) ([]map[string]any, error) {
		schema, err := read(ctx)
		if err != nil || schema == nil {
			return nil, cmp.Or(err, errors.New("the service published no schema"))
		}
		return []map[string]any{schema}, nil
	})
	if err != nil || len(schemas) == 0 {
		return nil
	}
	return schemas[0]
}

// Refused returns what a failed reply says: the field it refused, the values it accepts and the limit it states.
func Refused(failure *Failure) (listing.Refusal, bool) {
	if failure == nil || failure.Status < 400 || failure.Status >= 500 {
		return listing.Refusal{}, false
	}
	return listing.Read(failure.Status, failure.Message), true
}

// Size returns the WxH size for the shape: of the sizes the model accepts, the one whose ratio is nearest the shape's, otherwise a size of
// the shape at about a megapixel.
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

// dimensions reads a WxH size.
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

// Nearest returns the value of the list nearest the one asked for: the value itself when listed, otherwise, for ratios such as 16:9, the
// listed ratio nearest it, otherwise the first value. Empty when the list is empty.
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
