package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/openai/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/speech/compatible"
	"github.com/lotekrelay/icebath/v2/internal/speech/listing"
)

// realtimeRate is the sample rate expected by the OpenAI realtime transcription API.
const realtimeRate = 24000

// live opens a realtime transcription session over WebSocket, resampling 16 kHz audio to 24 kHz. Returns nil if no API key is configured.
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
	ask.Fits = compatible.Speaking(hints.Language)
	model, err := c.Choose(ctx, job, ask)
	if err != nil {
		return nil, err
	}
	w := &realtime{job: job, catalog: c, ask: ask, chosen: job.Text(config.StreamingModel, "") == "", tried: map[string]bool{model: true}, model: model,
		language: hints.Language, prompt: hints.Prompt, resample: speech.NewResampler(speech.LiveRate, realtimeRate)}
	return speech.Socketed(ctx, job.Config.Getenv, config.Name, speech.SocketURL(base, "/realtime", "intent=transcription"), http.Header{"Authorization": {"Bearer " + key}},
		speech.LiveRate, w, partial), nil
}

// KeyAdvice returns setup guidance when the server rejects the WebSocket for a missing key (speech.Unkeyed).
func (w *realtime) KeyAdvice() string { return w.catalog.KeyAdvice }

// realtime manages a realtime transcription WebSocket session and adapts its language field or model when the server rejects them.
type realtime struct {
	job     *speech.Job
	catalog compatible.Catalog
	ask     compatible.Ask
	// chosen is true when no model was explicitly configured, allowing fallback to other offered models, at most compatible.Tries of them.
	chosen bool
	tried  map[string]bool
	// switched tracks whether the language field format was already toggled in this session.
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

// update sends the session configuration with the active model and learned language field format.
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

// reshape handles a server error event by switching the language field format or trying the next offered model if none was configured. It
// reports whether the session was updated.
func (w *realtime) reshape(detail map[string]any) bool {
	raw, err := json.Marshal(map[string]any{"error": detail})
	if err != nil {
		return false
	}
	refusal := listing.Read(http.StatusBadRequest, string(raw))
	switch {
	case w.language != "" && !w.switched && (compatible.Concerns(refusal, "language") || compatible.Concerns(refusal, "languages")):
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
		log.Info().Msgf("The %s realtime session rejected the language field; retrying as %s", config.Name, strings.TrimSuffix(next, "[]"))
		return w.update() == nil
	case w.catalog.RefusedBy(w.job, speech.KindRealtime, w.model, refusal) && w.chosen && len(w.tried) < compatible.Tries:
		next, err := w.catalog.Choose(w.job.Context(), w.job, w.ask)
		if err != nil || w.tried[next] {
			return false
		}
		log.Info().Msgf("The %s realtime session rejected model %s; trying %s", config.Name, w.model, next)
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

// End commits the audio buffer or completes immediately if no audio was sent.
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
