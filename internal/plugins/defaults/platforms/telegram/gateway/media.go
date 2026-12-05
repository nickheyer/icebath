package gateway

import (
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	_ "github.com/gen2brain/avif"
	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"

	_ "github.com/nickheyer/icebath/v2/internal/heic"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Photo limits: shrinkFrom is the size above which a non-JPEG picture is converted to JPEG before it is sent as a photo, photoSide is the
// JPEG's longest side because Telegram caps photos at that size, photoQuality is its JPEG quality, and pixelsMost is the pixel limit for
// decoding a picture. A larger picture is treated as a decompression bomb and sent unchanged
const (
	shrinkFrom   = 1 << 20
	photoSide    = 1600
	photoQuality = 85
	pixelsMost   = 1 << 27
)

// How long ffprobe may read a video, and ffmpeg take a picture of it
const (
	probeLimit = 20 * time.Second
	coverLimit = 30 * time.Second
)

// What a video shows Telegram before it plays: the size of its pictures, how long it lasts, and a picture of it that is a JPEG in the
// profile's scratch folder for the caller to remove, empty for none
type shape struct {
	width, height int
	seconds       float64
	cover         string
}

// What ffprobe reads of a video: the size of the pictures of its first stream of them, and how long it lasts
type probe struct {
	Streams []struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	} `json:"streams"`
	Format struct {
		Duration string `json:"duration"`
	} `json:"format"`
}

// The scratch folder of the profile, where the files made on the way to Telegram go
func (b *bot) scratch() string {
	return terminal.Scratch(b.link.Config.ProfileDir(b.link.Config.Profile()))
}

// A JPEG made of a picture Telegram would rather not take as a photo, in the profile's scratch folder for the caller to remove: one of a
// kind Telegram shows no photo of, and one larger than a megabyte that is no JPEG, laid on white where it lets light through and shrunk
// to the size of Telegram's photos. False where the picture is fine as it is or can't be read, which then goes as it is
func (b *bot) shrunk(path string) (string, bool) {
	file, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", false
	}
	size, format, err := image.DecodeConfig(file)
	if err != nil || size.Width*size.Height > pixelsMost {
		return "", false
	}
	switch format {
	case "heic", "avif", "bmp", "tiff":
	case "png", "webp":
		if info.Size() < shrinkFrom {
			return "", false
		}
	default:
		return "", false
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", false
	}
	picture, _, err := image.Decode(file)
	if err != nil {
		b.link.Log().Debug().Str("file", path).Err(err).Msg("A picture could not be read to be made a JPEG, so it is sent as it is")
		return "", false
	}
	bounds := picture.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	if side := max(width, height); side > photoSide {
		width, height = max(width*photoSide/side, 1), max(height*photoSide/side, 1)
	}
	canvas := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(canvas, canvas.Bounds(), &image.Uniform{C: color.White}, image.Point{}, draw.Src)
	draw.CatmullRom.Scale(canvas, canvas.Bounds(), picture, bounds, draw.Over, nil)
	made, err := os.CreateTemp(b.scratch(), "telegram-*.jpg")
	if err != nil {
		return "", false
	}
	err = jpeg.Encode(made, canvas, &jpeg.Options{Quality: photoQuality})
	if closed := made.Close(); err == nil {
		err = closed
	}
	if err != nil {
		os.Remove(made.Name())
		b.link.Log().Debug().Str("file", path).Err(err).Msg("A picture could not be made a JPEG, so it is sent as it is")
		return "", false
	}
	return made.Name(), true
}

// What a video of this computer shows Telegram before it plays, as the computer's ffprobe reads it and its ffmpeg takes a picture of it a
// quarter of the way in. Nothing of what they can't read, and nothing at all where the computer has no speech or neither program
func (b *bot) measured(ctx context.Context, path string) shape {
	if b.speech == nil {
		return shape{}
	}
	job := b.speech.Job(b.link.Config)
	ffprobe := job.FFprobe(ctx)
	if ffprobe == "" {
		return shape{}
	}
	argv := []string{ffprobe, "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=width,height:format=duration", "-of", "json",
		path}
	captured, err := speech.Run(ctx, argv, probeLimit, job.Environ(nil))
	if err != nil {
		b.link.Log().Debug().Str("file", path).Str("error", strs.Head(speech.Detail(captured, err), 300)).
			Msg("ffprobe could not read a video")
		return shape{}
	}
	var read probe
	if err := json.Unmarshal([]byte(captured.Stdout), &read); err != nil || len(read.Streams) == 0 {
		return shape{}
	}
	found := shape{width: read.Streams[0].Width, height: read.Streams[0].Height}
	found.seconds, _ = strconv.ParseFloat(strings.TrimSpace(read.Format.Duration), 64)
	ffmpeg := job.FFmpeg(ctx)
	if ffmpeg == "" {
		return found
	}
	made, err := os.CreateTemp(job.Scratch(), "telegram-*.jpg")
	if err != nil {
		return found
	}
	made.Close()
	// Telegram shows a picture of a video at most 320 pixels on a side
	at := strconv.FormatFloat(max(found.seconds, 0)/4, 'f', 2, 64)
	argv = []string{ffmpeg, "-v", "error", "-y", "-ss", at, "-i", path, "-frames:v", "1", "-vf",
		"scale=320:320:force_original_aspect_ratio=decrease", "-q:v", "6", made.Name()}
	if captured, err := speech.Run(ctx, argv, coverLimit, job.Environ(nil)); err != nil {
		os.Remove(made.Name())
		b.link.Log().Debug().Str("file", path).Str("error", strs.Head(speech.Detail(captured, err), 300)).
			Msg("ffmpeg could not take a picture of a video")
		return found
	}
	if info, err := os.Stat(made.Name()); err != nil || info.Size() == 0 {
		os.Remove(made.Name())
		return found
	}
	found.cover = made.Name()
	return found
}

// How long a recording of this computer lasts as the computer's ffprobe reads it, zero where it can't
func (b *bot) lasts(ctx context.Context, path string) float64 {
	if b.speech == nil {
		return 0
	}
	seconds, _ := b.speech.Job(b.link.Config).Duration(ctx, path)
	return seconds
}
