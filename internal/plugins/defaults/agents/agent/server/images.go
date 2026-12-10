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

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/images"
	"github.com/nickheyer/icebath/v2/internal/provider"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Quality of a JPEG made for a model that takes JPEG images and not PNG ones
const jpegQuality = 90

// Refusal of the images a window's message hands the model, nil when each is an image icebath reads and no larger than an image of a
// chat's message may be. An image of a type every vision model reads keeps its bytes, any other, such as a BMP, TIFF, HEIC, AVIF or ICO
// image, is converted to PNG, and each is sent as the type its bytes say whatever type it was sent as
func checkedImages(media []*sessionsv1.Media) error {
	for i, item := range media {
		data, nth := item.GetData(), strs.Ordinal(i+1)
		kind := images.Sniff(data)
		switch {
		case len(data) == 0:
			return refusedImage("The %s image of the message is empty. Attach it again.", nth)
		case len(data) > chatImageLimit:
			return refusedImage("The %s image in the message is %s, over the %s image limit. Send a smaller one.", nth,
				strs.Size(float64(len(data))), strs.Size(chatImageLimit))
		case kind == "image/svg+xml":
			return refusedImage("The %s image in the message is an SVG drawing, which a model can't read. Send it as a PNG or JPEG image.", nth)
		}
		mime, fitted, err := fitImage(data, item.GetMimeType(), images.Universal)
		var bomb *images.Bomb
		switch {
		case errors.As(err, &bomb):
			return refusedImage("The %s image in the message has %s pixels, more than the %s a model is handed. Send a smaller one.", nth,
				strs.Number(float64(bomb.Pixels)), strs.Number(images.MaxPixels))
		case err != nil && kind == "":
			return refusedImage("The %s attachment of the message is not an image icebath can read. Send a PNG, JPEG, GIF, WebP, BMP, TIFF, "+
				"HEIC, AVIF or ICO image.", nth)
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

// Name a person reads of an image type, such as HEIC for image/heic
func imageName(kind string) string {
	switch kind {
	case "image/x-icon":
		return "ICO"
	case "image/webp":
		return "WebP"
	}
	return strings.ToUpper(strings.TrimPrefix(kind, "image/"))
}

// Image types a route takes: the ones its provider kind names, otherwise the ones every vision API takes
func imageTypes(spec provider.Spec) []string {
	var out []string
	for _, kind := range spec.ImageTypes {
		if kind = strings.ToLower(strings.TrimSpace(kind)); kind != "" && !slices.Contains(out, kind) {
			out = append(out, kind)
		}
	}
	if len(out) == 0 {
		return images.Universal
	}
	return out
}

// Type and bytes of an image as a model that takes the accepted types reads it: the bytes as they are, with the type they say, when that
// type is among them, otherwise the image's first frame converted to PNG, or to JPEG for a model that takes JPEG images and not PNG ones.
// mime is the type the image was given as, which counts only for bytes whose type can't be told from them. An error for bytes that are no
// image icebath reads, and a *images.Bomb for one too large to decode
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
		// A JPEG has no transparency, so the image is laid on white first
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

// Messages of a request with each image converted to a type the route takes, as its provider kind says (Spec.ImageTypes), and sent as
// the type its bytes say. An image that can't be converted is left out of the request and its message says so. Media that is no image,
// such as a video, stays as it is. The messages themselves when no image needed a change
func (a *Agent) routeImages(r *run, spec provider.Spec, messages []*sessionsv1.Message) []*sessionsv1.Message {
	var out []*sessionsv1.Message
	types := imageTypes(spec)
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
					Msg("An image the model can't take as it is could not be converted, so the request leaves it out")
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
			note := "[" + strs.Count(lost, "image") + " left out: not of a type the model takes, and it could not be converted]"
			copied.Text, copied.Sent = strings.TrimSpace(contexts.Text(copied)+"\n\n"+note), ""
		}
		out[i] = copied
	}
	if out == nil {
		return messages
	}
	return out
}
