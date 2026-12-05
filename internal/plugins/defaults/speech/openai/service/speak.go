package service

import (
	"context"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/speech"
)

// charsPerToken is the characters one token of text is counted as, when a refusal states a text limit in tokens.
const charsPerToken = 4

// Voices returns the list of the voices that the service's refusals listed as accepted for the model.
func (c Catalog) Voices(model string) speech.List {
	return speech.List{Service: c.Service, Name: "voices " + model, Source: []string{c.address()}}
}

// Speak sends one speech request with the model and reads the refusal. When the service refuses the voice, the voices listed in the refusal
// are saved as the model's voices, and when the user did not set a voice (chosen), the first listed voice is sent once more. When the text
// is over the model's limit, the limit is saved for the model, and when path is a file, the text is spoken again in pieces under the limit
// and joined.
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
		log.Info().Msgf("%s refused %d characters of text and stated a %d character limit, so the text is spoken in pieces", c.Service,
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
	log.Info().Msgf("%s refused the voice %q and listed the voices it accepts, so the voice %s is used", c.Service, voice, refusal.Accepted[0])
	return whole(refusal.Accepted[0])
}

// Voice returns the voice to speak with: the setting's voice, otherwise the first voice that the service's refusals listed for the model,
// otherwise an empty voice. The service then uses its default voice, or refuses the request and lists the voices it accepts.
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
