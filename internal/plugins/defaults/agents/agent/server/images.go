package server

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/images"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// jpegQuality is the JPEG encoding quality used when a model requires JPEG instead of PNG.
const jpegQuality = 90

// checkedImages validates and normalizes message image attachments to PNG or JPEG, returning an InvalidArgument error if any is empty,
// oversized, SVG, or unreadable.
func checkedImages(media []*sessionsv1.Media) error {
	for i, item := range media {
		data, nth := item.GetData(), strs.Ordinal(i+1)
		kind := images.Sniff(data)
		switch {
		case len(data) == 0:
			return refusedImage("The %s image in the message is empty. Attach it again.", nth)
		case len(data) > chatImageLimit:
			return refusedImage("The %s image in the message is %s, over the %s image limit. Send a smaller image.", nth,
				strs.Size(float64(len(data))), strs.Size(chatImageLimit))
		case kind == "image/svg+xml":
			return refusedImage("The %s image in the message is an SVG drawing, which a model can't read. Send it as a PNG or JPEG image.", nth)
		}
		mime, fitted, err := fitImage(data, item.GetMimeType(), images.Universal)
		var bomb *images.Bomb
		switch {
		case errors.As(err, &bomb):
			return refusedImage("The %s image in the message has %s pixels, exceeding the %s pixel limit. Send a smaller image.", nth,
				strs.Number(float64(bomb.Pixels)), strs.Number(images.MaxPixels))
		case err != nil && kind == "":
			return refusedImage("The %s attachment in the message is not a supported image format. Send a PNG, JPEG, GIF, WebP, BMP, TIFF, "+
				"HEIC, AVIF, or ICO image.", nth)
		case err != nil:
			return refusedImage("The %s image in the message is a %s image that could not be converted for the model. Send it as a PNG or "+
				"JPEG image.", nth, imageName(kind))
		}
		item.MimeType, item.Data = mime, fitted
	}
	return nil
}

func refusedImage(format string, args ...any) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf(format, args...))
}

// imageName returns a human-readable format name for a MIME type (e.g., HEIC for image/heic).
func imageName(kind string) string {
	switch kind {
	case "image/x-icon":
		return "ICO"
	case "image/webp":
		return "WebP"
	}
	return strings.ToUpper(strings.TrimPrefix(kind, "image/"))
}

// imageTypes returns the normalized MIME types in listed, defaulting to images.Universal.
func imageTypes(listed []string) []string {
	var out []string
	for _, kind := range listed {
		if kind = strings.ToLower(strings.TrimSpace(kind)); kind != "" && !slices.Contains(out, kind) {
			out = append(out, kind)
		}
	}
	if len(out) == 0 {
		return images.Universal
	}
	return out
}

// fitImage returns image bytes in an accepted MIME type, converting to PNG or JPEG if needed, and falls back to mime when sniffing fails.
func fitImage(data []byte, mime string, accepted []string) (string, []byte, error) {
	kind := images.Sniff(data)
	if kind != "" && slices.Contains(accepted, kind) {
		return kind, data, nil
	}
	if !slices.Contains(accepted, "image/png") && slices.Contains(accepted, "image/jpeg") {
		img, err := images.Decode(data, cmp.Or(kind, mime))
		if err != nil {
			return "", nil, err
		}
		// JPEG has no alpha channel, so composite onto white.
		flat := image.NewRGBA(image.Rect(0, 0, img.Bounds().Dx(), img.Bounds().Dy()))
		draw.Draw(flat, flat.Bounds(), image.White, image.Point{}, draw.Src)
		draw.Draw(flat, flat.Bounds(), img, img.Bounds().Min, draw.Over)
		var out bytes.Buffer
		if err := jpeg.Encode(&out, flat, &jpeg.Options{Quality: jpegQuality}); err != nil {
			return "", nil, err
		}
		return "image/jpeg", out.Bytes(), nil
	}
	converted, err := images.PNG(data, cmp.Or(kind, mime))
	if err != nil {
		return "", nil, err
	}
	return "image/png", converted, nil
}

// routeImages converts message images to MIME types the server behind route decodes (the route kind's list, or a local runtime's list
// for a custom provider pointed at it), dropping unconvertible images with a note and leaving non-image media unchanged.
func (a *Agent) routeImages(r *run, route provider.Route, messages []*sessionsv1.Message) []*sessionsv1.Message {
	var out []*sessionsv1.Message
	types := imageTypes(a.models.Host().ImageTypes(a.settings(r), route))
	for i, m := range messages {
		if len(m.GetMedia()) == 0 {
			continue
		}
		media := make([]*sessionsv1.Media, 0, len(m.GetMedia()))
		changed, lost := false, 0
		for _, item := range m.GetMedia() {
			kind := images.Sniff(item.GetData())
			switch {
			case kind == "" && !strings.HasPrefix(strings.ToLower(item.GetMimeType()), "image/"),
				kind != "" && kind == item.GetMimeType() && slices.Contains(types, kind):
				media = append(media, item)
				continue
			}
			mime, fitted, err := fitImage(item.GetData(), item.GetMimeType(), types)
			if err != nil {
				log.Warn().Str("session", r.sessionID()).Str("type", cmp.Or(kind, item.GetMimeType())).Err(err).
					Msg("Failed to convert unsupported image format, omitting it from request")
				changed, lost = true, lost+1
				continue
			}
			media = append(media, &sessionsv1.Media{MimeType: mime, Data: fitted})
			changed = true
		}
		if !changed {
			continue
		}
		if out == nil {
			out = slices.Clone(messages)
		}
		copied := contexts.Copy(m)
		copied.Media = media
		if lost > 0 {
			note := "[" + strs.Count(lost, "image") + " omitted: unsupported format and conversion failed]"
			copied.Text, copied.Sent = strings.TrimSpace(contexts.Text(copied)+"\n\n"+note), ""
		}
		out[i] = copied
	}
	if out == nil {
		return messages
	}
	return out
}
