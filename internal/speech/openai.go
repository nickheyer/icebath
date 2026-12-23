package speech

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dlclark/regexp2/v2"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// OpenAI calls OpenAI-compatible audio endpoints with SDK-style retries and timeouts.
type OpenAI struct {
	Key     string
	BaseURL string
	// Retry count after the initial attempt and per-attempt request timeout.
	Retries int
	Timeout time.Duration
	// Profile environment for proxy and root CA configuration (direct with system roots when nil).
	Env httpx.Env
	// Base headers included on every request (such as OpenAI-Project), overridden by per-call headers.
	Headers map[string]string
	// KeyAdvice is added to the error when the service refuses who the request is from (HTTP 401 or 403): which key to set so the
	// service is sent one. Empty adds nothing.
	KeyAdvice string
}

// SpeechClient constructs an OpenAI client with two retries and a 10-minute per-attempt timeout.
func SpeechClient(env httpx.Env, key, base string) OpenAI {
	return OpenAI{Key: key, BaseURL: base, Retries: 2, Timeout: 600 * time.Second, Env: env}
}

// APIError represents an HTTP error response from an OpenAI-compatible API.
type APIError struct {
	Status int
	Body   any
}

// Format status code and extracted service error message.
func (e *APIError) Error() string {
	return fmt.Sprintf("Error code %d: %s", e.Status, cmp.Or(httpx.Message(e.Body), Text(e.Body)))
}

// HTTPStatus returns the status the service answered with.
func (e *APIError) HTTPStatus() int { return e.Status }

// ConnectionError represents a transport failure or request timeout.
type ConnectionError struct {
	Timeout bool
	Err     error
}

func (e *ConnectionError) Error() string {
	if e.Timeout {
		return "Request timed out."
	}
	return "Connection error."
}

func (e *ConnectionError) Unwrap() error { return e.Err }

// SpeechRequest configures a single OpenAI-compatible TTS request.
type SpeechRequest struct {
	Model, Voice, Text string
	// Target output file path; its extension determines the requested audio format.
	Path string
	// Playback speed multiplier (1 omits the speed parameter).
	Speed        float64
	Instructions string
	// Additional request body fields (such as lang_code).
	Extra map[string]any
}

// ResponseFormat maps the output file extension to an OpenAI TTS response_format ("opus" for .ogg, "wav", "flac", or "mp3").
func ResponseFormat(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".ogg":
		return "opus"
	case ".wav":
		return "wav"
	case ".flac":
		return "flac"
	}
	return "mp3"
}

// Speak synthesizes r.Text to r.Path.
func (c OpenAI) Speak(ctx context.Context, r SpeechRequest) error {
	body := map[string]any{"model": r.Model, "voice": r.Voice, "input": r.Text, "response_format": ResponseFormat(r.Path)}
	if r.Speed != 1 {
		body["speed"] = max(0.25, min(4, r.Speed))
	}
	if r.Instructions != "" {
		body["instructions"] = r.Instructions
	}
	for name, value := range r.Extra {
		body[name] = value
	}
	return c.Speech(ctx, body, map[string]string{"X-Idempotency-Key": uuid.NewString()}, r.Path)
}

// Speech posts body to audio/speech and writes the audio response to path.
func (c OpenAI) Speech(ctx context.Context, body map[string]any, headers map[string]string, path string) error {
	response, err := c.SpeechStream(ctx, body, headers)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(response.Body, AudioCap+1))
	if err == nil && n > AudioCap {
		err = fmt.Errorf("speech audio response exceeds %d bytes", AudioCap)
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		_ = os.Remove(path)
	}
	return err
}

// SpeechStream posts body to audio/speech and returns the open HTTP response for streaming.
func (c OpenAI) SpeechStream(ctx context.Context, body map[string]any, headers map[string]string) (*http.Response, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return c.send(ctx, "audio/speech", "application/json", "application/octet-stream", payload, headers)
}

// Transcription uploads path to audio/transcriptions with form fields, returning plain text or decoded JSON.
func (c OpenAI) Transcription(ctx context.Context, path string, fields [][2]string) (any, error) {
	parts := make([]Part, 0, len(fields)+1)
	text := false
	for _, f := range fields {
		parts = append(parts, Part{Name: f[0], Value: f[1]})
		text = text || f[0] == "response_format" && f[1] == "text"
	}
	parts = append(parts, Part{Name: "file", File: path, Type: MediaType(path)})
	form, kind, err := Form(parts)
	if err != nil {
		return nil, err
	}
	response, err := c.send(ctx, "audio/transcriptions", kind, "application/json", form, nil)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, BodyCap+1))
	if err != nil {
		return nil, &ConnectionError{Err: err}
	}
	if len(raw) > BodyCap {
		return nil, fmt.Errorf("transcription response exceeds %d bytes", BodyCap)
	}
	if text {
		return string(raw), nil
	}
	var decoded any
	if json.Unmarshal(raw, &decoded) != nil {
		return string(raw), nil
	}
	return decoded, nil
}

// send executes an HTTP POST with retries on connection errors and retryable HTTP status codes.
func (c OpenAI) send(ctx context.Context, path, kind, accept string, payload []byte, headers map[string]string) (*http.Response, error) {
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if base == "" {
		return nil, errors.New("This speech service has no address. Set its base_url in /settings " + speechconfig.TTS + " or /settings " +
			speechconfig.STT + ".")
	}
	endpoint := base + "/" + path
	timeout := cmp.Or(c.Timeout, 600*time.Second)
	env := c.Env
	if env == nil {
		env = func(string) string { return "" }
	}
	for attempt := 0; ; attempt++ {
		bounded, cancel := context.WithTimeout(ctx, timeout)
		request, err := http.NewRequestWithContext(bounded, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			cancel()
			return nil, err
		}
		request.Header.Set("Authorization", "Bearer "+c.Key)
		request.Header.Set("Content-Type", kind)
		request.Header.Set("Accept", accept)
		request.Header.Set("User-Agent", Agent)
		request.Header.Set("X-Stainless-Retry-Count", strconv.Itoa(attempt))
		for name, value := range c.Headers {
			request.Header.Set(name, value)
		}
		for name, value := range headers {
			request.Header.Set(name, value)
		}
		response, err := httpx.Client(env, 0).Do(request)
		if err != nil {
			cancel()
			if attempt < c.Retries && ctx.Err() == nil {
				// Abort retry backoff immediately if the caller context finishes.
				select {
				case <-ctx.Done():
				case <-time.After(httpx.Backoff(attempt, nil)):
					continue
				}
			}
			ne, isNet := errors.AsType[net.Error](err)
			return nil, &ConnectionError{Timeout: isNet && ne.Timeout() || errors.Is(err, context.DeadlineExceeded), Err: err}
		}
		if response.StatusCode >= 200 && response.StatusCode < 300 {
			response.Body = released{ReadCloser: response.Body, cancel: cancel}
			return response, nil
		}
		raw, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		response.Body.Close()
		cancel()
		if attempt < c.Retries && httpx.Retried(response.StatusCode, response.Header) {
			select {
			case <-ctx.Done():
				return nil, &ConnectionError{Err: ctx.Err()}
			case <-time.After(httpx.Backoff(attempt, response.Header)):
				continue
			}
		}
		var detail any = string(raw)
		var parsed any
		if json.Unmarshal(raw, &parsed) == nil {
			if object, ok := parsed.(map[string]any); ok {
				if inner, ok := object["error"]; ok {
					parsed = inner
				}
			}
			detail = parsed
		}
		return nil, Unkeyed(&APIError{Status: response.StatusCode, Body: detail}, c.KeyAdvice)
	}
}

// released wraps a response body to cancel the attempt timeout context on Close.
type released struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (r released) Close() error {
	err := r.ReadCloser.Close()
	r.cancel()
	return err
}

// ReplyError represents a structured transcription response missing transcript text.
type ReplyError struct{ Message string }

func (e *ReplyError) Error() string { return e.Message }

// asrText strips leading language tags and <asr_text> wrappers emitted by some ASR models.
var asrText = sync.OnceValue(func() *regexp2.Regexp {
	return regexp2.MustCompile(`^\s*language\s+[\w.-]+(?:\s*<audio_language>[^<]*</audio_language>)?\s*<asr_text>\s*(?<text>.*)`,
		regexp2.IgnoreCase|regexp2.Singleline|regexp2.Unicode)
})

// TranscriptOf extracts transcript text from a plain string or JSON transcription response.
func TranscriptOf(reply any) (string, error) {
	var text string
	switch v := reply.(type) {
	case string:
		text = strings.TrimSpace(v)
	case map[string]any:
		s, ok := v["text"].(string)
		if !ok {
			if failure := v["error"]; failure != nil && failure != "" && failure != false {
				return "", &ReplyError{Message: Text(failure)}
			}
			return "", &ReplyError{Message: "Transcription response has no text"}
		}
		text = strings.TrimSpace(s)
	default:
		text = strings.TrimSpace(Text(v))
	}
	if m, _ := asrText().FindStringMatch(text); m != nil {
		return strings.TrimSpace(m.GroupByName("text").String()), nil
	}
	return text, nil
}

// OpenAITranscribe sends an OpenAI-compatible transcription request with language and prompt hints,
// adapting rejected parameters from error responses, filtering silent segments, and transcoding unsupported files to m4a.
func (j *Job) OpenAITranscribe(ctx context.Context, r Recognizer, client OpenAI, path, model string, hints Hints, label string, models List) Transcript {
	create := func(file string) (any, error) {
		learned := j.Learned(r.Name, model)
		format, formatRefused := learned.Refused["response_format"]
		if !formatRefused {
			format = "verbose_json"
		}
		var fields [][2]string
		if model != "" {
			fields = append(fields, [2]string{"model", model})
		}
		if format != "" {
			fields = append(fields, [2]string{"response_format", format})
		}
		if hints.Language != "" {
			name := cmp.Or(learned.Refused["language"], "language")
			fields = append(fields, [2]string{name, hints.Language})
			log.Debug().Msgf("Using language hint '%s' for %s STT", hints.Language, label)
		}
		if prompt := []rune(hints.Prompt); len(prompt) > 0 {
			if learned.Prompt > 0 && len(prompt) > learned.Prompt {
				prompt = prompt[len(prompt)-learned.Prompt:]
			}
			fields = append(fields, [2]string{"prompt", string(prompt)})
		}
		return client.Transcription(ctx, file, fields)
	}
	send := func(file string) (any, error) {
		reply, err := create(file)
		for range 2 {
			if err == nil || !j.reshaped(r, model, hints, err, models) {
				break
			}
			reply, err = create(file)
		}
		return reply, err
	}
	reply, err := send(path)
	if refused, ok := errors.AsType[*APIError](err); ok {
		failing := refused.Status >= 500
		lower := strings.ToLower(refused.Error())
		if failing || strings.Contains(lower, "unsupported") || strings.Contains(lower, "corrupted") || strings.Contains(lower, "invalid file") {
			work, werr := os.MkdirTemp(j.Scratch(), "icebath-stt-")
			if werr != nil {
				return r.OpenAIFailure(werr, path, label)
			}
			defer os.RemoveAll(work)
			converted, why := j.Compact(ctx, path, work)
			switch {
			case why != "" && !failing:
				return r.Failure(why)
			case why == "":
				log.Info().
					Msgf("Retrying %s STT after transcoding %s to m4a (API rejected the original container)", label, filepath.Base(path))
				reply, err = send(converted)
			}
		}
	}
	if err != nil {
		return r.OpenAIFailure(err, path, label)
	}
	if text, filtered, scored := Scored(reply); scored {
		if filtered {
			log.Info().Msgf("%s marked every segment of %s as silence", label, filepath.Base(path))
			return Transcript{Success: true, Filtered: true, Provider: label}
		}
		Transcribed(path, label, model, text)
		return Transcript{Success: true, Text: text, Provider: label}
	}
	text, err := TranscriptOf(reply)
	if err != nil {
		return r.OpenAIFailure(err, path, label)
	}
	Transcribed(path, label, model, text)
	return Transcript{Success: true, Text: text, Provider: label}
}

// reshaped inspects a 4xx refusal, updates learned model constraints, and reports whether to retry immediately.
func (j *Job) reshaped(r Recognizer, model string, hints Hints, err error, models List) bool {
	refusal, ok := Refusal(err)
	if !ok || refusal.Status < 400 || refusal.Status >= 500 {
		return false
	}
	learned := j.Learned(r.Name, model)
	switch {
	case refusal.Names("model") && len(refusal.Accepted) > 0 && models.Service != "":
		j.Taught(models, KindTranscription, refusal.Accepted)
		return false
	case refusal.Names("response_format"):
		if _, done := learned.Refused["response_format"]; done && learned.Refused["response_format"] == "" {
			return false
		}
		format := ""
		for _, accepted := range refusal.Accepted {
			if accepted == "json" || accepted == "verbose_json" {
				format = accepted
				break
			}
		}
		j.Learn(r.Name, model, func(learned *Row) { refuse(learned, "response_format", format) })
		return true
	case hints.Language != "" && (refusal.Names("language") || refusal.Names("languages") || refusal.Names("languages[]")):
		sent := cmp.Or(learned.Refused["language"], "language")
		next := ""
		for _, accepted := range append(slices.Clone(refusal.Accepted), refusal.Field) {
			if strings.HasPrefix(accepted, "language") && accepted != sent {
				next = accepted
				break
			}
		}
		if next == "" {
			next = map[bool]string{true: "languages[]", false: "language"}[sent == "language"]
		}
		if next == "languages" {
			next = "languages[]"
		}
		if next == sent {
			return false
		}
		j.Learn(r.Name, model, func(learned *Row) { refuse(learned, "language", next) })
		return true
	case hints.Prompt != "" && refusal.Names("prompt") && refusal.Ceiling > 0:
		most, isChars := refusal.Characters()
		if tokens, isTokens := refusal.Tokens(); isTokens {
			most, isChars = tokens*charsPerToken, true
		}
		if !isChars || learned.Prompt == most {
			return false
		}
		j.Learn(r.Name, model, func(learned *Row) { learned.Prompt = most })
		return true
	}
	if seconds, isTime := refusal.Seconds(); isTime && learned.Seconds != seconds {
		j.Learn(r.Name, model, func(learned *Row) { learned.Seconds = seconds })
	} else if size, isSize := refusal.Bytes(); isSize && learned.Bytes != size {
		j.Learn(r.Name, model, func(learned *Row) { learned.Bytes = size })
	}
	return false
}

// charsPerToken estimates character budget per token when prompt limits are reported in tokens.
const charsPerToken = 4

// refuse records a rejected request field and its replacement value or field name.
func refuse(learned *Row, field, remedy string) {
	if learned.Refused == nil {
		learned.Refused = map[string]string{}
	}
	learned.Refused[field] = remedy
}

// OpenAIFailure converts a failed OpenAI-compatible transcription error into a Transcript.
func (r Recognizer) OpenAIFailure(err error, path, label string) Transcript {
	if errors.Is(err, os.ErrPermission) {
		return r.Failure("Permission denied: " + path)
	}
	if reply, ok := errors.AsType[*ReplyError](err); ok {
		return r.Failure(reply.Message)
	}
	if _, ok := errors.AsType[*ConnectionError](err); ok {
		return r.Failure("Connection error: " + err.Error())
	}
	if _, ok := errors.AsType[*APIError](err); ok {
		return r.Failure("API error: " + err.Error())
	}
	log.Error().Msgf("%s transcription failed: %v", label, err)
	return r.Failure(fmt.Sprintf("Transcription failed: %v", err))
}

// CloudFailure converts a failed custom cloud transcription error into a Transcript.
func (r Recognizer) CloudFailure(err error, path, label, detail string) Transcript {
	if errors.Is(err, os.ErrPermission) {
		return r.Failure("Permission denied: " + path)
	}
	if reply, ok := errors.AsType[*ReplyError](err); ok {
		return r.Failure(reply.Message)
	}
	log.Error().Msgf("%s failed: %v", label, err)
	return r.Failure(label + " failed: " + cmp.Or(detail, err.Error()))
}

// Replied parses a cloud transcription HTTP response, extracting detail on error status and mapping empty text to NoSpeech.
func (r Recognizer) Replied(response *http.Response, err error, path, label string, detail func(map[string]any) string,
	text func(map[string]any) (string, error)) (Transcript, map[string]any) {
	if err != nil {
		return r.CloudFailure(err, path, label+" transcription", ""), nil
	}
	raw, err := Body(response, label, 0)
	if err != nil {
		return r.CloudFailure(err, path, label+" transcription", ""), nil
	}
	if response.StatusCode != http.StatusOK {
		message := Readable(string(raw))
		var parsed map[string]any
		if json.Unmarshal(raw, &parsed) == nil {
			if d := detail(parsed); d != "" {
				message = d
			}
		}
		return r.Failure(fmt.Sprintf("%s API error (HTTP %d): %s", label, response.StatusCode, message)), nil
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return r.CloudFailure(fmt.Errorf("%s transcription reply is not a JSON object: %w", label, err), path, label+" transcription", ""), nil
	}
	transcript, err := text(body)
	if err != nil {
		return r.CloudFailure(err, path, label+" transcription", ""), nil
	}
	if transcript == "" {
		return Transcript{Error: label + " returned empty transcript", NoSpeech: true, Provider: r.Name}, nil
	}
	return r.Heard(transcript), body
}
