package gateway

import (
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/image/draw"

	"github.com/lotekrelay/icebath/v2/internal/images"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Photo conversion limits: non-JPEGs above shrinkFrom (or formats Telegram rejects) are converted to JPEG
// capped at photoSide px. Images exceeding pixelsMost are skipped as potential decompression bombs, and files over convertMost
// are sent unmodified without being read.
const (
	shrinkFrom   = 1 << 20
	photoSide    = 1600
	photoQuality = 85
	pixelsMost   = 1 << 27
	convertMost  = 256 << 20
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

// shrunk converts unsupported or oversized non-JPEG images into a white-backed JPEG sized for Telegram. The image is read through
// the guarded images reader, which contains a panicking decoder and applies images.MaxPixels, after its size is checked against
// pixelsMost. Returns ("", false) when the image can be sent as-is or cannot be decoded.
func (b *bot) shrunk(path string) (string, bool) {
	// Only a regular file is opened: opening a named pipe waits for a writer.
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	file, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	// Sniff format from the first 512 bytes (all images.Sniff needs) to avoid reading unmodified files into memory.
	head := make([]byte, 512)
	read, err := io.ReadFull(file, head)
	if err != nil && read == 0 {
		return "", false
	}
	mime := images.Sniff(head[:read])
	switch mime {
	case "image/heic", "image/avif", "image/bmp", "image/tiff":
	case "image/png", "image/webp":
		if info.Size() < shrinkFrom {
			return "", false
		}
	default:
		return "", false
	}
	if info.Size() > convertMost {
		b.link.Log().Debug().Str("file", path).Int64("bytes", info.Size()).Msg("Image too large to convert to JPEG, sending original")
		return "", false
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", false
	}
	data, err := io.ReadAll(io.LimitReader(file, convertMost+1))
	if err != nil || len(data) > convertMost {
		return "", false
	}
	if width, height, err := images.Size(data, mime); err != nil || int64(width)*int64(height) > pixelsMost {
		return "", false
	}
	picture, err := images.Decode(data, mime)
	if err != nil {
		b.link.Log().Debug().Str("file", path).Err(err).Msg("Failed to decode image for JPEG conversion, sending original")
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
	found.cover = b.thumbnail(ctx, job, path, max(found.seconds, 0)/4)
	return found
}

// thumbnail extracts one frame of path at seek seconds (the first frame when seek is negative) as a temporary JPEG fitted inside
// 320x320, Telegram's thumbnail limit on both sides, or returns empty. The caller deletes the file.
func (b *bot) thumbnail(ctx context.Context, job *speech.Job, path string, seek float64) string {
	ffmpeg := job.FFmpeg(ctx)
	if ffmpeg == "" {
		return ""
	}
	made, err := os.CreateTemp(job.Scratch(), "telegram-*.jpg")
	if err != nil {
		return ""
	}
	made.Close()
	argv := []string{ffmpeg, "-v", "error", "-y"}
	if seek >= 0 {
		argv = append(argv, "-ss", strconv.FormatFloat(seek, 'f', 2, 64))
	}
	argv = append(argv, "-i", path, "-an", "-frames:v", "1", "-vf", "scale=320:320:force_original_aspect_ratio=decrease", "-q:v", "6",
		made.Name())
	if captured, err := speech.Run(ctx, argv, coverLimit, job.Environ(nil)); err != nil {
		os.Remove(made.Name())
		b.link.Log().Debug().Str("file", path).Str("error", strs.Head(speech.Detail(captured, err), 300)).
			Msg("ffmpeg failed to extract a thumbnail")
		return ""
	}
	if info, err := os.Stat(made.Name()); err != nil || info.Size() == 0 {
		os.Remove(made.Name())
		return ""
	}
	return made.Name()
}

// tagMost caps the performer and title Telegram shows in its music player.
const tagMost = 256

// tagged reads an audio file's artist and title tags for Telegram's music player, and extracts its embedded cover art as a temporary
// JPEG thumbnail the caller deletes.
func (b *bot) tagged(ctx context.Context, path string) (performer, title, cover string) {
	if b.speech == nil {
		return "", "", ""
	}
	job := b.speech.Job(b.link.Config)
	ffprobe := job.FFprobe(ctx)
	if ffprobe == "" {
		return "", "", ""
	}
	argv := []string{ffprobe, "-v", "error", "-show_entries", "format_tags=artist,title:stream=codec_type", "-of", "json", path}
	captured, err := speech.Run(ctx, argv, probeLimit, job.Environ(nil))
	if err != nil {
		b.link.Log().Debug().Str("file", path).Str("error", strs.Head(speech.Detail(captured, err), 300)).Msg("ffprobe failed to read audio tags")
		return "", "", ""
	}
	var read struct {
		Streams []struct {
			Kind string `json:"codec_type"`
		} `json:"streams"`
		Format struct {
			Tags map[string]string `json:"tags"`
		} `json:"format"`
	}
	if err := json.Unmarshal([]byte(captured.Stdout), &read); err != nil {
		return "", "", ""
	}
	for name, value := range read.Format.Tags {
		switch value = strs.Head(strings.TrimSpace(value), tagMost); strings.ToLower(name) {
		case "artist":
			performer = value
		case "title":
			title = value
		}
	}
	for _, stream := range read.Streams {
		if stream.Kind == "video" {
			cover = b.thumbnail(ctx, job, path, -1)
			break
		}
	}
	return performer, title, cover
}

// lasts returns the duration in seconds of an audio file using ffprobe, falling back to the file's own headers.
func (b *bot) lasts(ctx context.Context, path string) float64 {
	if b.speech != nil {
		if seconds, _ := b.speech.Job(b.link.Config).Duration(ctx, path); seconds > 0 {
			return seconds
		}
	}
	return fileLength(path)
}
