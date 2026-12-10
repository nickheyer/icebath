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

// Extra keys for per-operation video duration limits learned from API errors.
const (
	// referenceLength caps video duration in seconds for reference-image requests.
	referenceLength = "reference_max_duration"
	// extensionLength caps video extension duration in seconds.
	extensionLength = "extension_max_duration"
)

// imageList builds a generation.Listing for xAI image models.
func (s *Services) imageList(cfg *config.Config, bearer web.XAI) generation.Listing {
	return generation.Listing{Service: xaiconfig.Name, Name: "image", Source: []string{bearer.BaseURL, bearer.Key},
		Read: reader(cfg, bearer, "/image-generation-models", generation.Image)}
}

// videoList builds a generation.Listing for xAI video models.
func (s *Services) videoList(cfg *config.Config, bearer web.XAI) generation.Listing {
	return generation.Listing{Service: xaiconfig.Name, Name: "video", Source: []string{bearer.BaseURL, bearer.Key},
		Read: reader(cfg, bearer, "/video-generation-models", generation.Video)}
}

// reader fetches and parses an xAI model listing endpoint.
func reader(cfg *config.Config, bearer web.XAI, path string, kind generation.Kind) func(ctx context.Context) ([]generation.Model, error) {
	return func(ctx context.Context) ([]generation.Model, error) {
		if bearer.Key == "" {
			return nil, errors.New("xAI model listing requires an API key or Grok sign-in")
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

// listed converts an xAI model JSON entry into a generation.Model.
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

// price formats xAI *_price fields, which are denominated in 0.0001 USD units.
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

// inputs returns a predicate matching models that support all required input modalities.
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

// pick selects a compatible xAI model for the requested modalities, substituting another listed model with a note if needed.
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
		// Fall back to the first usable model when none declares the required inputs.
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

// imageRow returns metadata for model or the configured xAI image model.
func (s *Services) imageRow(ctx context.Context, cfg *config.Config, bearer web.XAI, model string) generation.Model {
	_, row, _, _ := pick(ctx, cfg, s.imageList(cfg, bearer), xaiconfig.ImageModel, model)
	return row
}

// videoRow returns metadata for the configured xAI text-to-video model.
func (s *Services) videoRow(ctx context.Context, cfg *config.Config, bearer web.XAI) generation.Model {
	_, row, _, _ := pick(ctx, cfg, s.videoList(cfg, bearer), xaiconfig.VideoModel, cfg.GetString(xaiconfig.VideoModel), "text")
	return row
}

// Resolutions returns available image resolutions for the active xAI image model.
func (s *Services) Resolutions(cfg *config.Config) []config.Option {
	ctx, cancel := waiting()
	defer cancel()
	return shaping.Options(s.imageRow(ctx, cfg, s.viewed(cfg), cfg.GetString(xaiconfig.ImageModel)).Resolutions)
}

// ExtensionLimit returns the learned maximum video extension duration in seconds, or 0 if unknown.
func (s *Services) ExtensionLimit(cfg *config.Config) int {
	ctx, cancel := waiting()
	defer cancel()
	row := s.videoRow(ctx, cfg, s.viewed(cfg))
	most, _ := generation.Learned(cfg, xaiconfig.Name, row.ID).Extra[extensionLength].(float64)
	return int(most)
}

// videoTakes returns supported modalities, options, and notes for the active xAI video model.
func (s *Services) videoTakes(cfg *config.Config) generation.VideoTakes {
	ctx, cancel := waiting()
	defer cancel()
	row := s.videoRow(ctx, cfg, s.viewed(cfg))
	lines := []string{"chaining: for edit/extend pass the public HTTPS MP4 in `video` or `public_url` from the earlier xAI result (files-cdn). For " +
		"image-to-video / reference-to-video pass public image URLs the same way"}
	if notice := storageOf(cfg, xaiconfig.VideoKey).notice("video_gen"); notice != "" {
		lines = append(lines, "storage: "+notice)
	}
	// Aggregate supported modalities across listed models since pick can route image inputs to another compatible model.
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
