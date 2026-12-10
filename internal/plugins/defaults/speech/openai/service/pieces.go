package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Pieces splits text that exceeds the server character limit, synthesizes each chunk, and concatenates the audio with ffmpeg.
func Pieces(ctx context.Context, job *speech.Job, text, path string, most int, speak func(ctx context.Context, text, path string) error) error {
	parts := speech.Split(text, most)
	if len(parts) < 2 {
		return fmt.Errorf("text length %d exceeds the %d-character limit", len([]rune(text)), most)
	}
	ffmpeg := job.FFmpeg(ctx)
	if ffmpeg == "" {
		return speech.Misconfigured(fmt.Sprintf("Text exceeds the %d-character request limit, and ffmpeg is required to join chunks.", most))
	}
	work, err := os.MkdirTemp(job.Scratch(), "icebath-tts-pieces-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	ext := strings.ToLower(filepath.Ext(path))
	var entries strings.Builder
	for i, part := range parts {
		piece := filepath.Join(work, fmt.Sprintf("piece%03d%s", i+1, ext))
		if err := speak(ctx, part, piece); err != nil {
			return err
		}
		entries.WriteString("file " + strs.Quote(piece) + "\n")
	}
	list := filepath.Join(work, "pieces.txt")
	if err := os.WriteFile(list, []byte(entries.String()), 0o600); err != nil {
		return err
	}
	joined := filepath.Join(work, "joined"+ext)
	argv := []string{ffmpeg, "-y", "-loglevel", "error", "-f", "concat", "-safe", "0", "-i", list, "-vn"}
	switch ext {
	case ".mp3", ".wav":
		argv = append(argv, "-c:a", "copy")
	case ".ogg", ".opus":
		argv = append(argv, "-c:a", "libopus", "-ac", "1", "-b:a", "64k")
	}
	captured, err := speech.Run(ctx, append(argv, joined), 120*time.Second, job.Environ(nil))
	if err != nil {
		return fmt.Errorf("failed to join audio chunks: %s", strs.Head(speech.Detail(captured, err), 500))
	}
	if info, err := os.Stat(joined); err != nil || info.Size() == 0 {
		return errors.New("concatenating audio chunks produced no output")
	}
	data, err := os.ReadFile(joined)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}
