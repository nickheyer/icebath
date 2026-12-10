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

// Photo conversion limits: non-JPEGs above shrinkFrom (or formats Telegram rejects) are converted to JPEG
// capped at photoSide px; images exceeding pixelsMost are skipped as potential decompression bombs.
const (
	shrinkFrom   = 1 << 20
	photoSide    = 1600
	photoQuality = 85
	pixelsMost   = 1 << 27
)

// Timeouts for ffprobe inspection and ffmpeg thumbnail extraction.
const (
	probeLimit = 20 * time.Second
	coverLimit = 30 * time.Second
)

// shape holds probed video dimensions, duration, and a temporary JPEG thumbnail path (caller-owned).
type shape struct {
	width, height int
	seconds       float64
	cover         string
}

// probe decodes JSON metadata returned by ffprobe.
type probe struct {
	Streams []struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	} `json:"streams"`
	Format struct {
		Duration string `json:"duration"`
	} `json:"format"`
}

// scratch returns the profile scratch directory for temporary media files.
func (b *bot) scratch() string {
	return terminal.Scratch(b.link.Config.ProfileDir(b.link.Config.Profile()))
}

// shrunk converts unsupported or oversized non-JPEG images into a white-backed JPEG sized for Telegram.
// Returns ("", false) when the image can be sent as-is or cannot be decoded.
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
		b.link.Log().Debug().Str("file", path).Err(err).Msg("Failed to decode image for JPEG conversion; sending original")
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
		b.link.Log().Debug().Str("file", path).Err(err).Msg("Failed to encode image as JPEG; sending original")
		return "", false
	}
	return made.Name(), true
}

// measured probes video dimensions, duration, and extracts a thumbnail frame when ffprobe/ffmpeg are available.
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
			Msg("ffprobe failed to inspect video")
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
	// Telegram caps video thumbnail dimensions at 320px per side.
	at := strconv.FormatFloat(max(found.seconds, 0)/4, 'f', 2, 64)
	argv = []string{ffmpeg, "-v", "error", "-y", "-ss", at, "-i", path, "-frames:v", "1", "-vf",
		"scale=320:320:force_original_aspect_ratio=decrease", "-q:v", "6", made.Name()}
	if captured, err := speech.Run(ctx, argv, coverLimit, job.Environ(nil)); err != nil {
		os.Remove(made.Name())
		b.link.Log().Debug().Str("file", path).Str("error", strs.Head(speech.Detail(captured, err), 300)).
			Msg("ffmpeg failed to extract video thumbnail")
		return found
	}
	if info, err := os.Stat(made.Name()); err != nil || info.Size() == 0 {
		os.Remove(made.Name())
		return found
	}
	found.cover = made.Name()
	return found
}

// lasts returns the duration in seconds of an audio file using ffprobe, or 0 if unavailable.
func (b *bot) lasts(ctx context.Context, path string) float64 {
	if b.speech == nil {
		return 0
	}
	seconds, _ := b.speech.Job(b.link.Config).Duration(ctx, path)
	return seconds
}
