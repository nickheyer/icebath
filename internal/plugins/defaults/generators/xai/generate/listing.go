package generate

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/openai/shaping"
	xaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/xai/config"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

const liveLimit = 10 * time.Second

// Extra keys for the length limits that a refusal stated for one kind of video request, besides the model's own MaxDuration.
const (
	// referenceLength is the longest video in seconds made from reference pictures.
	referenceLength = "reference_max_duration"
	// extensionLength is the longest extension in seconds.
	extensionLength = "extension_max_duration"
)

// imageList returns xAI's image model listing for the bearer.
func (s *Services) imageList(cfg *config.Config, bearer web.XAI) generation.Listing {
	return generation.Listing{Service: xaiconfig.Name, Name: "image", Source: []string{bearer.BaseURL, bearer.Key},
		Read: reader(cfg, bearer, "/image-generation-models", generation.Image)}
}

// videoList returns xAI's video model listing for the bearer.
func (s *Services) videoList(cfg *config.Config, bearer web.XAI) generation.Listing {
	return generation.Listing{Service: xaiconfig.Name, Name: "video", Source: []string{bearer.BaseURL, bearer.Key},
		Read: reader(cfg, bearer, "/video-generation-models", generation.Video)}
}

// reader returns the reader for one xAI model listing: every listed model with all its fields. A reply in an unknown shape is logged and
// gives an empty list.
func reader(cfg *config.Config, bearer web.XAI, path string, kind generation.Kind) func(ctx context.Context) ([]generation.Model, error) {
	return func(ctx context.Context) ([]generation.Model, error) {
		if bearer.Key == "" {
			return nil, errors.New("xAI lists its models only with an API key or a Grok sign-in")
		}
		address := bearer.BaseURL + path
		reply, err := generation.Get(ctx, cfg.Getenv, address, map[string]string{"Authorization": "Bearer " + bearer.Key}, liveLimit)
		if err != nil {
			return nil, httpx.Said(err, bearer.BaseURL, bearer.Shown)
		}
		items := generation.List(reply, "models")
		if items == nil {
			items = generation.List(reply, "data")
		}
		if items == nil {
			return nil, listing.Unexpected("xAI", bearer.Shown+path, reply)
		}
		var rows []generation.Model
		for _, item := range items {
			if row, ok := listed(generation.Object(item), kind); ok {
				rows = append(rows, row)
			}
		}
		if len(rows) == 0 && len(items) > 0 {
			return nil, listing.Unexpected("xAI", bearer.Shown+path, reply)
		}
		return rows, nil
	}
}

// listed returns a listed model's row: its id, inputs, aliases, prompt limit, price and every other field.
func listed(item map[string]any, kind generation.Kind) (generation.Model, bool) {
	id := generation.Text(item, "id")
	if id == "" {
		id = generation.Text(item, "name")
	}
	if id == "" {
		return generation.Model{}, false
	}
	row := generation.Model{ID: id, Kind: kind, Inputs: listing.Texts(item["input_modalities"]), Price: price(item)}
	shaping.Fill(item, &row)
	if kind == generation.Video {
		for _, input := range []string{"text", "image"} {
			if slices.Contains(row.Inputs, input) {
				row.Modalities = append(row.Modalities, input)
			}
		}
	}
	return row, true
}

// price returns a listed model's prices, each with the unit in its key. xAI states prices in units of 0.0001 dollars.
func price(item map[string]any) string {
	var parts []string
	for _, key := range slices.Sorted(maps.Keys(item)) {
		unit, ok := strings.CutSuffix(strings.ToLower(key), "_price")
		if !ok {
			continue
		}
		amount, isNumber := item[key].(float64)
		if !isNumber {
			parsed, err := strconv.ParseFloat(strings.TrimSpace(generation.Text(item, key)), 64)
			if err != nil {
				continue
			}
			amount = parsed
		}
		if amount <= 0 {
			continue
		}
		parts = append(parts, "$"+strconv.FormatFloat(amount/10000, 'f', -1, 64)+" per "+strings.ReplaceAll(unit, "_", " "))
	}
	return strings.Join(parts, ", ")
}

// inputs returns the test that a listed model takes every one of the inputs, or does not state its inputs.
func inputs(wanted ...string) func(generation.Model) bool {
	return func(row generation.Model) bool {
		for _, input := range wanted {
			if !shaping.Takes(row, input) {
				return false
			}
		}
		return true
	}
}

// pick returns the model for an xAI request: the requested model when it takes the inputs or its inputs are unstated, otherwise the
// first listed model stated to take them, otherwise the requested model, and xAI's refusal then speaks. Without a requested model it is
// the setting, otherwise the first listed model that fits. The note gives the reason for replacing the requested model.
func pick(ctx context.Context, cfg *config.Config, list generation.Listing, setting, asked string, wanted ...string) (string, generation.Model, string, error) {
	rows, _ := generation.Listed(ctx, cfg, list, false)
	usable, takes := shaping.Fits(cfg, xaiconfig.Name, generation.Kind(list.Name)), inputs(wanted...)
	fits := func(row generation.Model) bool { return usable(row) && takes(row) }
	if asked = strings.TrimSpace(asked); asked != "" {
		row, found := shaping.Find(rows, asked)
		if !found || fits(row) {
			if !found {
				row = generation.Known(cfg, xaiconfig.Name, generation.Model{ID: asked})
			}
			return asked, row, "", nil
		}
		if other, ok := generation.FirstModel(rows, func(r generation.Model) bool { return len(r.Inputs) > 0 && fits(r) }); ok {
			return other.ID, other, asked + " does not take " + strings.Join(wanted, " and ") + " input, so " + other.ID + " was used", nil
		}
		return asked, row, "", nil
	}
	model, err := generation.Choose(ctx, cfg, setting, list, fits)
	if err != nil {
		// No listed model states the inputs, so the first usable one is asked, and its refusal speaks
		if model = generation.Default(ctx, cfg, list, usable); model == "" {
			return "", generation.Model{}, "", err
		}
	}
	row, found := shaping.Find(rows, model)
	if !found {
		row = generation.Known(cfg, xaiconfig.Name, generation.Model{ID: model})
	}
	return model, row, "", nil
}

// imageRow returns the known facts for the given image model, otherwise for the configured image model.
func (s *Services) imageRow(ctx context.Context, cfg *config.Config, bearer web.XAI, model string) generation.Model {
	_, row, _, _ := pick(ctx, cfg, s.imageList(cfg, bearer), xaiconfig.ImageModel, model)
	return row
}

// videoRow returns the known facts for the configured video model for a video made from text.
func (s *Services) videoRow(ctx context.Context, cfg *config.Config, bearer web.XAI) generation.Model {
	_, row, _, _ := pick(ctx, cfg, s.videoList(cfg, bearer), xaiconfig.VideoModel, cfg.GetString(xaiconfig.VideoModel), "text")
	return row
}

// Resolutions returns the image resolutions that xAI's listing or refusals state for the image model the settings choose.
func (s *Services) Resolutions(cfg *config.Config) []config.Option {
	ctx, cancel := waiting()
	defer cancel()
	return shaping.Options(s.imageRow(ctx, cfg, s.viewed(cfg), cfg.GetString(xaiconfig.ImageModel)).Resolutions)
}

// ExtensionLimit returns the longest extension in seconds that a refusal stated for the video model, 0 while none has.
func (s *Services) ExtensionLimit(cfg *config.Config) int {
	ctx, cancel := waiting()
	defer cancel()
	row := s.videoRow(ctx, cfg, s.viewed(cfg))
	most, _ := generation.Learned(cfg, xaiconfig.Name, row.ID).Extra[extensionLength].(float64)
	return int(most)
}

// videoTakes returns the configured video model's takes from its listing and refusals, and the inputs that some listed model takes. A
// model with unstated inputs takes text and an image.
func (s *Services) videoTakes(cfg *config.Config) generation.VideoTakes {
	ctx, cancel := waiting()
	defer cancel()
	row := s.videoRow(ctx, cfg, s.viewed(cfg))
	lines := []string{"chaining: for edit/extend pass the public HTTPS MP4 in `video` or `public_url` from the earlier xAI result (files-cdn). For " +
		"image-to-video / reference-to-video pass public image URLs the same way"}
	if notice := storageOf(cfg, xaiconfig.VideoKey).notice("video_gen"); notice != "" {
		lines = append(lines, "storage: "+notice)
	}
	// A video from a still goes to the first listed model that takes images, so the service takes every input some listed model takes
	rows, _ := generation.Listed(ctx, cfg, s.videoList(cfg, s.viewed(cfg)), false)
	var modalities []string
	for _, listed := range append(rows, row) {
		for _, input := range []string{"text", "image"} {
			if (len(listed.Inputs) == 0 || slices.Contains(listed.Inputs, input)) && !slices.Contains(modalities, input) {
				modalities = append(modalities, input)
			}
		}
	}
	_, seedRefused := row.Refused["seed"]
	return generation.VideoTakes{Modalities: modalities, Aspects: row.Aspects, Resolutions: row.Resolutions, MinDuration: row.MinDuration,
		MaxDuration: row.MaxDuration, Seed: !seedRefused, References: shaping.References(row), Notes: lines}
}
