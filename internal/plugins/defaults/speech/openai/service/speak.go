package service

import (
	"context"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/speech"
)

// charsPerToken estimates characters per token when an API error reports a token limit.
const charsPerToken = 4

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
