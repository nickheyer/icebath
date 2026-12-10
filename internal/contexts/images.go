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

	"github.com/rs/zerolog/log"
	"golang.org/x/image/draw"

	"github.com/nickheyer/icebath/v2/internal/images"
	"github.com/nickheyer/icebath/v2/internal/provider"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

const (
	// Longest side a picture keeps by default when a provider refused one as too large
	shrinkDimension = 8000
	// Shortest side a shrink goes down to
	shrinkFloor = 64
)

var (
	patchLimit = regexp.MustCompile(`exceeding the limit of\s*([0-9]{2,7})`)
	sideLimit  = regexp.MustCompile(`max allowed size(?:\s+for [^:]+)?:\s*([0-9]{3,5})\s*pixels?`)
)

// Text a tool result or a reply that calls tools is left with once its pictures are taken out and nothing else is left of it
const imagesRemoved = "[image content removed: the server does not support images]"

// Copies of the messages without their pictures, for a picture the server could not decode: the videos stay, which the model reads. A tool
// result or a reply that calls tools left with nothing reads imagesRemoved, which keeps its call paired, and any other message left with
// nothing is dropped. The input itself when none carries a picture
func WithoutImages(messages []*sessionsv1.Message) []*sessionsv1.Message {
	return without(messages, func(media *sessionsv1.Media) bool { return strings.HasPrefix(media.GetMimeType(), "image/") })
}

// Copies of the messages as WithoutImages makes them, the videos taken out as well, for a model that takes text only
func WithoutMedia(messages []*sessionsv1.Message) []*sessionsv1.Message {
	return without(messages, func(*sessionsv1.Media) bool { return true })
}

// without takes the media out that gone says, as WithoutImages does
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

// Longest side in pixels a provider's refusal of a picture allows, the default when it says none
func ImageLimit(message string) int {
	text := strings.ToLower(message)
	within := func(n int) int {
		if n < 512 || n > 8000 {
			return shrinkDimension
		}
		return n
	}
	if strings.Contains(text, "patches after processing") {
		if m := patchLimit.FindStringSubmatch(text); m != nil {
			if limit, err := strconv.Atoi(m[1]); err == nil {
				return within(int(math.Sqrt(float64(limit))) * 32)
			}
		}
		return shrinkDimension
	}
	if strings.Contains(text, "image") && strings.Contains(text, "dimension") && strings.Contains(text, "max allowed size") {
		if m := sideLimit.FindStringSubmatch(text); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil {
				return within(n)
			}
		}
	}
	return shrinkDimension
}

// Messages with their pictures shrunk under the size and longest side a provider takes, and whether any changed. false as well when a
// picture over the limits could not be shrunk, so sending them again would be refused again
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

// Picture shrunk under the limits, whether it was, and whether it is over them and could not be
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
	// Decoded under the bound on pixels, so an image that would decode to more than memory holds is refused, not decoded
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

// Picture on white, as JPEG keeps no transparency
func opaque(img image.Image) image.Image {
	bounds := img.Bounds()
	out := image.NewRGBA(bounds)
	draw.Draw(out, bounds, &image.Uniform{C: color.White}, image.Point{}, draw.Src)
	draw.Draw(out, bounds, img, bounds.Min, draw.Over)
	return out
}
