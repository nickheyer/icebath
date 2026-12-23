package compatible

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// charsPerToken estimates characters per token when an API error reports a token limit.
const charsPerToken = 4

// probe is the short phrase spoken to prove a model and voice before a client is sent to them.
const probe = "Ready."

// Voices returns the persisted list of accepted voices learned from error responses for model.
func (c Catalog) Voices(model string) speech.List {
	return speech.List{Service: c.Service, Name: "voices " + model, Source: []string{c.address()}}
}

// Speak sends a TTS request and handles text-limit or voice rejections, splitting oversized text and retrying with learned accepted voices
// when no voice was configured.
func (c Catalog) Speak(ctx context.Context, job *speech.Job, model, voice string, chosen bool, text, path string,
	send func(ctx context.Context, voice, text, path string) error) error {
	whole := func(voice string) error {
		err := send(ctx, voice, text, path)
		refusal, ok := speech.Refusal(err)
		if !ok || path == "" || refusal.Status < 400 || refusal.Status >= 500 || !Concerns(refusal, "input") && !Concerns(refusal, "text") {
			return err
		}
		most, stated := refusal.Characters()
		if tokens, inTokens := refusal.Tokens(); inTokens {
			most, stated = tokens*charsPerToken, true
		}
		if !stated || most >= utf8.RuneCountInString(text) {
			return err
		}
		job.Learn(c.Site(), model, func(learned *speech.Row) { learned.Chars = most })
		log.Info().Msgf("%s rejected %d characters (limit %d); splitting into chunks", c.Service,
			utf8.RuneCountInString(text), most)
		return Pieces(ctx, job, text, path, most, func(ctx context.Context, piece, out string) error { return send(ctx, voice, piece, out) })
	}
	err := whole(voice)
	refusal, ok := speech.Refusal(err)
	if !ok || refusal.Status < 400 || refusal.Status >= 500 || !Concerns(refusal, "voice") && !Concerns(refusal, "voice_id") {
		return err
	}
	if len(refusal.Accepted) > 0 {
		job.Taught(c.Voices(model), speech.KindVoice, refusal.Accepted)
	}
	if !chosen || len(refusal.Accepted) == 0 || refusal.Accepted[0] == voice {
		return err
	}
	log.Info().Msgf("%s rejected voice %q; retrying with accepted voice %s", c.Service, voice, refusal.Accepted[0])
	return whole(refusal.Accepted[0])
}

// Voice returns the configured voice, the first learned voice for model, or "" to use the server default.
func (c Catalog) Voice(ctx context.Context, job *speech.Job, setting, model string) string {
	if voice := job.Text(setting, ""); voice != "" {
		return voice
	}
	rows, _ := job.Rows(ctx, c.Voices(model), false)
	if row, ok := speech.First(rows, nil); ok {
		return row.ID
	}
	return ""
}

// Voiced returns a speech model and voice the service has proven, so a client that calls the service by itself never gets a pair it
// refuses. pick returns the voice to try with a model and whether it was chosen automatically. A pair no request proved yet is spoken once
// with a short phrase through say: a refused model falls back through the offered models when none is configured, and a refused voice
// chosen automatically gives way to one the service accepts.
func (c Catalog) Voiced(ctx context.Context, job *speech.Job, ask Ask, pick func(model string) (string, bool),
	say func(ctx context.Context, model, voice, text string) error) (string, string, error) {
	var voice string
	model, err := c.Attempt(ctx, job, ask, func(model string) error {
		picked, chosen := pick(model)
		voice = picked
		if c.verdict(job, ask.Kind, model) == served && c.verdict(job, voicing(model), spoken(picked)) == served {
			return nil
		}
		return c.Speak(ctx, job, model, picked, chosen, probe, "", func(ctx context.Context, tried, text, _ string) error {
			if err := say(ctx, model, tried, text); err != nil {
				return err
			}
			voice = tried
			return nil
		})
	})
	if err != nil {
		return "", "", err
	}
	c.judge(job, voicing(model), spoken(voice), served)
	return model, voice, nil
}

// voicing is the verdict kind under which the voices proven with model are kept.
func voicing(model string) string { return speech.KindVoice + " " + model }

// spoken is the verdict key of voice, with the service's default voice kept under its own key.
func spoken(voice string) string { return cmp.Or(voice, "\x00default") }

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
