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

// Pieces speaks text that a service refused for being over its limit. The text is split under the limit, each piece is spoken into its own
// file, and ffmpeg joins the audio into the path.
func Pieces(ctx context.Context, job *speech.Job, text, path string, most int, speak func(ctx context.Context, text, path string) error) error {
	parts := speech.Split(text, most)
	if len(parts) < 2 {
		return fmt.Errorf("the service refused %d characters of text with a limit of %d characters", len([]rune(text)), most)
	}
	ffmpeg := job.FFmpeg(ctx)
	if ffmpeg == "" {
		return speech.Misconfigured(fmt.Sprintf("The text is over the %d character limit for one request, and joining its pieces needs ffmpeg, "+
			"which is not installed.", most))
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
		return fmt.Errorf("the spoken pieces could not be joined: %s", strs.Head(speech.Detail(captured, err), 500))
	}
	if info, err := os.Stat(joined); err != nil || info.Size() == 0 {
		return errors.New("joining the spoken pieces did not produce any audio")
	}
	data, err := os.ReadFile(joined)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}
