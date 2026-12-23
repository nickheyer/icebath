package contexts

import (
	"bytes"
	"cmp"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"
	"golang.org/x/image/draw"

	"github.com/lotekrelay/icebath/v2/internal/images"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

const (
	// shrinkDimension is the default maximum image dimension when a provider rejects an oversized image.
	shrinkDimension = 8000
	// shrinkFloor is the minimum target dimension when downscaling oversized images.
	shrinkFloor = 64
)

var (
	patchLimit = lazyRegexp(`exceeding the limit of\s*([0-9]{2,7})`)
	sideLimit  = lazyRegexp(`max allowed size(?:\s+for [^:]+)?:\s*([0-9]{3,5})\s*pixels?`)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// imagesRemoved replaces stripped image content in tool results or tool-calling messages that would otherwise become empty.
const imagesRemoved = "[image content removed: the server does not support images]"

// WithoutImages returns a copy of messages with image attachments stripped (preserving video), returning the input slice if unchanged.
// Empty tool results and tool-calling messages receive imagesRemoved to keep tool pairs valid; other emptied messages are dropped.
func WithoutImages(messages []*sessionsv1.Message) []*sessionsv1.Message {
	return without(messages, func(media *sessionsv1.Media) bool { return strings.HasPrefix(media.GetMimeType(), "image/") })
}

// WithoutMedia strips all media attachments (including video) for text-only models.
func WithoutMedia(messages []*sessionsv1.Message) []*sessionsv1.Message {
	return without(messages, func(*sessionsv1.Media) bool { return true })
}

// without removes media matching gone using the same pairing-preservation rules as WithoutImages.
func without(messages []*sessionsv1.Message, gone func(*sessionsv1.Media) bool) []*sessionsv1.Message {
	held := func(m *sessionsv1.Message) bool { return slices.ContainsFunc(m.GetMedia(), gone) }
	if !slices.ContainsFunc(messages, held) {
		return messages
	}
	out := make([]*sessionsv1.Message, 0, len(messages))
	for _, m := range messages {
		if !held(m) {
			out = append(out, m)
			continue
		}
		stripped := Copy(m)
		stripped.Media = slices.DeleteFunc(slices.Clone(stripped.GetMedia()), gone)
		if len(stripped.GetMedia()) == 0 && strings.TrimSpace(cmp.Or(stripped.GetSent(), stripped.GetText())) == "" {
			if stripped.GetRole() != sessionsv1.Role_ROLE_TOOL && len(stripped.GetToolCalls()) == 0 {
				continue
			}
			stripped.Text, stripped.Sent = imagesRemoved, ""
		}
		out = append(out, stripped)
	}
	return out
}

// ImageLimit extracts the maximum allowed image dimension in pixels from a provider error message, or returns shrinkDimension.
func ImageLimit(message string) int {
	text := strings.ToLower(message)
	within := func(n int) int {
		if n < 512 || n > 8000 {
			return shrinkDimension
		}
		return n
	}
	if strings.Contains(text, "patches after processing") {
		if m := patchLimit().FindStringSubmatch(text); m != nil {
			if limit, err := strconv.Atoi(m[1]); err == nil {
				return within(int(math.Sqrt(float64(limit))) * 32)
			}
		}
		return shrinkDimension
	}
	if strings.Contains(text, "image") && strings.Contains(text, "dimension") && strings.Contains(text, "max allowed size") {
		if m := sideLimit().FindStringSubmatch(text); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil {
				return within(n)
			}
		}
	}
	return shrinkDimension
}

// ShrinkImages downscales or re-encodes oversized images to fit within longest pixels and provider.MaxImageBytes.
// Returns false if no images changed or if any oversized image could not be shrunk under the limits.
func ShrinkImages(messages []*sessionsv1.Message, longest int) ([]*sessionsv1.Message, bool) {
	out := make([]*sessionsv1.Message, len(messages))
	changed, stuck := 0, 0
	for i, m := range messages {
		out[i] = m
		if len(m.GetMedia()) == 0 {
			continue
		}
		var media []*sessionsv1.Media
		touched := false
		for _, item := range m.GetMedia() {
			shrunk, did, over := shrink(item, longest)
			media = append(media, shrunk)
			touched = touched || did
			if did {
				changed++
			}
			if over {
				stuck++
			}
		}
		if touched {
			copied := Copy(m)
			copied.Media = media
			out[i] = copied
		}
	}
	limit := float64(provider.MaxImageBytes) / (1024 * 1024)
	if changed > 0 {
		log.Info().Int("parts", changed).Float64("megabytes", limit).
			Msg("image-shrink recovery: re-encoded image part(s) to fit under the limit")
	}
	if stuck > 0 {
		log.Warn().Int("parts", stuck).Float64("megabytes", limit).Msg("image-shrink recovery: oversized image part(s) could not be " +
			"shrunk under the limit, not retrying (would re-send rejected payload)")
		return messages, false
	}
	return out, changed > 0
}

// shrink downscales or re-encodes media if oversized, returning (result, changed, failed).
func shrink(media *sessionsv1.Media, longest int) (*sessionsv1.Media, bool, bool) {
	if !strings.HasPrefix(media.GetMimeType(), "image/") {
		return media, false, false
	}
	data := media.GetData()
	width, height, err := images.Size(data, media.GetMimeType())
	known := err == nil
	over := dataURLChars(media) > provider.MaxImageBytes || known && max(width, height) > longest
	if !over {
		return media, false, false
	}
	// Decode with pixel-count bounds so decompression bombs are rejected without exhausting memory.
	img, err := images.Decode(data, media.GetMimeType())
	if err != nil {
		log.Warn().Err(err).Msg("image-shrink recovery: re-encode failed")
		return media, false, true
	}
	keepPNG := media.GetMimeType() == "image/png"
	current := img.Bounds().Size()
	scale := 1.0
	if side := max(current.X, current.Y); side > longest {
		scale = float64(longest) / float64(side)
	}
	for range 6 {
		size := image.Pt(max(int(float64(current.X)*scale), shrinkFloor), max(int(float64(current.Y)*scale), shrinkFloor))
		resized := img
		if size != current {
			canvas := image.NewNRGBA(image.Rectangle{Max: size})
			draw.CatmullRom.Scale(canvas, canvas.Bounds(), img, img.Bounds(), draw.Src, nil)
			resized = canvas
		}
		var encoded bytes.Buffer
		mime := "image/png"
		if keepPNG {
			err = png.Encode(&encoded, resized)
		} else {
			mime = "image/jpeg"
			err = jpeg.Encode(&encoded, opaque(resized), &jpeg.Options{Quality: 80})
		}
		if err != nil {
			log.Warn().Err(err).Msg("image-shrink recovery: re-encode failed")
			return media, false, true
		}
		shrunk := &sessionsv1.Media{MimeType: mime, Data: encoded.Bytes()}
		if dataURLChars(shrunk) <= provider.MaxImageBytes && max(size.X, size.Y) <= longest {
			return shrunk, true, false
		}
		if size.X == shrinkFloor || size.Y == shrinkFloor {
			break
		}
		scale *= 0.7
		keepPNG = false
	}
	return media, false, true
}

// opaque composites img onto a white background before JPEG encoding.
func opaque(img image.Image) image.Image {
	bounds := img.Bounds()
	out := image.NewRGBA(bounds)
	draw.Draw(out, bounds, &image.Uniform{C: color.White}, image.Point{}, draw.Src)
	draw.Draw(out, bounds, img, bounds.Min, draw.Over)
	return out
}
