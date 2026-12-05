package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/openai/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
)

// Rate OpenAI's realtime transcription takes
const realtimeRate = 24000

// Live transcription through OpenAI's realtime API, the 16 kHz audio resampled to 24 kHz. None without a key
func live(ctx context.Context, job *speech.Job, hints speech.Hints, partial func(string)) (speech.Live, error) {
	key, base, err := listenRoute(job)
	if err != nil {
		return nil, nil
	}
	c, _, err := listener(job)
	if err != nil {
		return nil, err
	}
	ask := realtimeModel
	ask.Fits = Speaking(hints.Language)
	model, err := c.Choose(ctx, job, ask)
	if err != nil {
		return nil, err
	}
	w := &realtime{job: job, catalog: c, ask: ask, chosen: job.Text(config.StreamingModel, "") == "", tried: map[string]bool{model: true}, model: model,
		language: hints.Language, prompt: hints.Prompt, resample: speech.NewResampler(speech.LiveRate, realtimeRate)}
	return speech.Socketed(ctx, job.Config.Getenv, config.Name, speech.SocketURL(base, "/realtime", "intent=transcription"), http.Header{"Authorization": {"Bearer " + key}},
		speech.LiveRate, w, partial), nil
}

// realtime is the wire for a realtime transcription session. When the service refuses the session's language field or model, the session
// is changed to match the refusal, and the result is saved for the next session.
type realtime struct {
	job     *speech.Job
	catalog Catalog
	ask     Ask
	// chosen is true when the user did not set a model, so a refused model can be replaced by the next offered model.
	chosen bool
	tried  map[string]bool
	// switched is true once the language field was changed in this session.
	switched                bool
	socket                  *speech.Socket
	model, language, prompt string
	resample                *speech.Resampler
	text                    string
	sent                    bool
}

func (w *realtime) Open(socket *speech.Socket) error {
	w.socket = socket
	return w.update()
}

// update sends the session's settings: its model, and its language under the field that the service taught for the model.
func (w *realtime) update() error {
	transcription := map[string]any{"model": w.model}
	if w.language != "" {
		if strings.HasPrefix(w.job.Learned(config.Name, w.model).Refused["language"], "languages") {
			transcription["languages"] = []string{w.language}
		} else {
			transcription["language"] = w.language
		}
	}
	if w.prompt != "" {
		transcription["prompt"] = w.prompt
	}
	return w.socket.JSON(map[string]any{"type": "session.update", "session": map[string]any{"type": "transcription", "audio": map[string]any{
		"input": map[string]any{"format": map[string]any{"type": "audio/pcm", "rate": realtimeRate}, "transcription": transcription, "turn_detection": nil}}}})
}

// reshape reads an error event as a refusal: a refused language field is sent under the other field name, and a refused model gives way
// to the next offered model when the user did not set a model. It reports whether the session was sent again.
func (w *realtime) reshape(detail map[string]any) bool {
	raw, err := json.Marshal(map[string]any{"error": detail})
	if err != nil {
		return false
	}
	refusal := listing.Read(http.StatusBadRequest, string(raw))
	switch {
	case w.language != "" && !w.switched && (Concerns(refusal, "language") || Concerns(refusal, "languages")):
		next := "languages[]"
		if strings.HasPrefix(w.job.Learned(config.Name, w.model).Refused["language"], "languages") {
			next = "language"
		}
		w.job.Learn(config.Name, w.model, func(learned *speech.Row) {
			if learned.Refused == nil {
				learned.Refused = map[string]string{}
			}
			learned.Refused["language"] = next
		})
		w.switched = true
		log.Info().Msgf("The %s realtime session refused its language field, so it is sent as %s", config.Name, strings.TrimSuffix(next, "[]"))
		return w.update() == nil
	case w.catalog.RefusedBy(w.job, speech.KindRealtime, w.model, refusal) && w.chosen:
		next, err := w.catalog.Choose(w.job.Context(), w.job, w.ask)
		if err != nil || w.tried[next] {
			return false
		}
		log.Info().Msgf("The %s realtime session refused the model %s, so the model %s is tried", config.Name, w.model, next)
		w.tried[next], w.model, w.switched = true, next, false
		return w.update() == nil
	}
	return false
}

func (w *realtime) Ready() bool { return true }

func (w *realtime) Send(socket *speech.Socket, chunk []byte) error {
	pcm := w.resample.Resample(chunk)
	if len(pcm) == 0 {
		return nil
	}
	w.sent = true
	return socket.JSON(map[string]any{"type": "input_audio_buffer.append", "audio": base64.StdEncoding.EncodeToString(pcm)})
}

// Commits the buffer, or finishes empty at once when no audio was sent
func (w *realtime) End(socket *speech.Socket) (*speech.Transcript, error) {
	if !w.sent {
		return &speech.Transcript{Success: true, Provider: config.Name}, nil
	}
	return nil, socket.JSON(map[string]any{"type": "input_audio_buffer.commit"})
}

func (w *realtime) Event(session *speech.Session, event map[string]any) (*speech.Transcript, error) {
	kind := speech.Field(event, "type")
	switch {
	case strings.HasSuffix(kind, "input_audio_transcription.delta"):
		w.text += speech.Field(event, "delta")
		session.Partial(w.text)
	case strings.HasSuffix(kind, "input_audio_transcription.completed"):
		w.catalog.Worked(w.job, speech.KindRealtime, w.model)
		transcript := speech.Field(event, "transcript")
		if transcript == "" {
			transcript = w.text
		}
		return session.Heard(transcript), nil
	case kind == "error":
		message := "provider error"
		if raw := event["error"]; speech.Held(raw) {
			detail, isObject := raw.(map[string]any)
			if !isObject {
				return nil, fmt.Errorf("OpenAI realtime error is %s instead of a mapping", speech.Kind(raw))
			}
			if text := speech.Field(detail, "message"); text != "" {
				message = text
			}
			if w.reshape(detail) {
				return nil, nil
			}
		}
		if strings.Contains(strings.ToLower(message), "buffer too small") {
			return session.Heard(""), nil
		}
		return session.Refused(message), nil
	}
	return nil, nil
}
