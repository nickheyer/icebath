// Package service implements text-to-speech and transcription for OpenAI and OpenAI-compatible audio APIs.
package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	openaiprovider "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/openai/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/openai/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/speech/compatible"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// link is the OpenAI API key management URL.
const link = "https://platform.openai.com/api-keys"

// noKey is the configuration error shown when no OpenAI API key is available.
const noKey = "OpenAI requires an API key for %s. Save it as " + config.AudioKeyEnv + " in the keys file of the profile, or connect an " +
	"OpenAI account with /providers."

// Model choices for speech, transcription and live transcription.
var (
	speechModel   = compatible.Ask{Setting: config.TTSModel, Kind: speech.KindSpeech, What: "speech model"}
	transcriber   = compatible.Ask{Setting: config.STTModel, Kind: speech.KindTranscription, What: "transcription model"}
	realtimeModel = compatible.Ask{Setting: config.StreamingModel, Kind: speech.KindRealtime, What: "live transcription model"}
)

func Register(registry *speech.Registry) {
	setup := speech.Setup{Keys: []string{config.AudioKeyEnv, config.KeyEnv}, SignIn: "openai", Link: link, Badge: "paid"}
	registry.Register(speech.Services{
		Speakers: []speech.Voice{{
			Name: config.Name, Title: "OpenAI TTS", About: "Natural voices, requires an OpenAI API key",
			Ready:      func(job *speech.Job) bool { _, _, err := speakRoute(job); return err == nil },
			Limit:      limit,
			Synthesize: synthesize,
			Stream: &speech.Stream{Rank: 3, Label: "OpenAI streaming TTS", Ready: func(job *speech.Job) bool { _, _, err := speakRoute(job); return err == nil },
				Open: stream},
			Opus:   speech.NativeOpus,
			Direct: voiced,
			Setup:  setup,
			Choices: []speech.Choices{
				speech.Offered(config.TTSVoice, func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
					c, _, err := speaker(job)
					if err != nil {
						return nil, err
					}
					model, err := c.Choose(ctx, job, speechModel)
					if err != nil {
						return nil, err
					}
					return job.Rows(ctx, c.Voices(model), false)
				}, nil),
				speech.Offered(config.TTSModel, offered(speaker, speech.KindSpeech), nil),
			},
		}},
		Recognizing: []speech.Recognizer{{
			Name: config.Name, Title: "OpenAI", About: "Accurate speech-to-text, requires an OpenAI API key", Cloud: true, Rank: 4,
			Detected: "OpenAI API",
			Missing: func(_ context.Context, job *speech.Job) string {
				_, _, err := listenRoute(job)
				if err != nil {
					return err.Error()
				}
				return ""
			},
			Model: func(job *speech.Job, model string) string {
				if model = strings.TrimSpace(model); model != "" {
					return model
				}
				c, _, err := listener(job)
				if err != nil {
					return job.Text(config.STTModel, "")
				}
				chosen, _ := c.Choose(job.Context(), job, transcriber)
				return chosen
			},
			Language:   func(job *speech.Job) string { return job.Text(config.STTLanguage, "") },
			Transcribe: transcribe,
			Live:       live,
			Direct:     direct,
			Setup:      setup,
			Choices: []speech.Choices{
				speech.Offered(config.STTModel, offered(listener, speech.KindTranscription), nil),
				speech.Offered(config.StreamingModel, offered(listener, speech.KindRealtime), nil),
			},
		}},
		Talking: []speech.Talker{talker(setup)},
	})
}

// offered returns a choice loader listing the models of the given kind from route that a person may pick.
func offered(route func(job *speech.Job) (compatible.Catalog, speech.OpenAI, error), kind string) func(ctx context.Context,
	job *speech.Job) ([]speech.Row, error) {
	return func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
		c, _, err := route(job)
		if err != nil {
			return nil, err
		}
		return c.Choices(ctx, job, kind)
	}
}

// limit returns the learned character limit per request for the current speech model, or 0 if none is recorded.
func limit(job *speech.Job) int {
	c, _, err := speaker(job)
	if err != nil {
		return 0
	}
	model, err := c.Choose(job.Context(), job, speechModel)
	if err != nil {
		return 0
	}
	return job.Learned(c.Site(), model).Chars
}

// route resolves the API key and base URL for OpenAI speech requests (TTS, STT, and live voice). The configured URL is always
// honored (defaulting to OpenAI) without silent fallback. It uses VOICE_TOOLS_OPENAI_KEY for any host, falls back to the main
// OpenAI key or connected account only for OpenAI's own host so keys never leak to third-party servers, and sends compatible.Keyless
// to custom hosts (attaching keyAdvice if the server rejects unauthenticated calls). what labels the request type in missing-key errors.
func route(job *speech.Job, setting, what string) (key, base string, err error) {
	base = job.Text(setting, openaiprovider.BaseURL)
	if dedicated := strings.TrimSpace(job.Getenv(config.AudioKeyEnv)); dedicated != "" {
		return dedicated, base, nil
	}
	if !httpx.BaseHostMatches(base, openaiprovider.Host) {
		return compatible.Keyless, base, nil
	}
	if key := job.KeyAuth(config.KeyEnv, provider.AuthAPIKey, config.Name); key != "" {
		return key, base, nil
	}
	return "", "", speech.Misconfigured(fmt.Sprintf(noKey, strings.ToLower(what)))
}

// keyAdvice returns guidance when a custom server rejects a keyless request, explaining which key env var to configure.
// Returns "" when a key was sent or base targets OpenAI directly.
func keyAdvice(key, base string) string {
	if key != compatible.Keyless || httpx.BaseHostMatches(base, openaiprovider.Host) {
		return ""
	}
	host := base
	if parsed, err := url.Parse(base); err == nil && parsed.Host != "" {
		host = parsed.Host
	}
	return "Set " + config.AudioKeyEnv + " in /keys to send a key to " + host + "."
}

// speakRoute resolves the API key and base URL for OpenAI TTS.
func speakRoute(job *speech.Job) (string, string, error) {
	return route(job, config.TTSBaseURL, "Text to speech")
}

// speaker returns the model catalog and TTS client for OpenAI.
func speaker(job *speech.Job) (compatible.Catalog, speech.OpenAI, error) {
	key, base, err := speakRoute(job)
	if err != nil {
		return compatible.Catalog{}, speech.OpenAI{}, err
	}
	headers, err := attributed(job, base)
	if err != nil {
		return compatible.Catalog{}, speech.OpenAI{}, err
	}
	client := speech.SpeechClient(job.Config.Getenv, key, base)
	client.Headers, client.KeyAdvice = headers, keyAdvice(key, base)
	return compatible.Catalog{Service: config.Name, Base: base, Key: key, Headers: headers, KeyAdvice: client.KeyAdvice}, client, nil
}

// extra returns optional request fields supported by OpenAI-compatible TTS servers, such as lang_code and consent_attestation.
func extra(job *speech.Job) map[string]any {
	extra := map[string]any{}
	if language := job.Text(config.TTSLanguage, ""); language != "" {
		extra["lang_code"] = language
	}
	if consent := job.Text(config.ConsentAttestation, ""); consent != "" {
		extra["consent_attestation"] = consent
	}
	return extra
}

func synthesize(ctx context.Context, job *speech.Job, request speech.Request) (string, error) {
	c, client, err := speaker(job)
	if err != nil {
		return "", err
	}
	speed, _ := job.Speed(request, config.Speed)
	_, err = c.Attempt(ctx, job, speechModel, func(model string) error {
		voice := c.Voice(ctx, job, config.TTSVoice, model)
		return c.Speak(ctx, job, model, voice, job.Text(config.TTSVoice, "") == "", request.Text, request.Path,
			func(ctx context.Context, voice, text, path string) error {
				return client.Speak(ctx, speech.SpeechRequest{Model: model, Voice: voice, Text: text, Path: path, Speed: speed,
					Instructions: request.Instructions, Extra: extra(job)})
			})
	})
	return request.Path, err
}

// contentRate matches the rate parameter in a Content-Type header, compiled on first use.
var contentRate = lazyRegexp("(?i)(?:^|[;\\s\\x0b\\x1c-\\x1f\\x{85}\\x{a0}])rate[\\s\\x0b\\x1c-\\x1f\\x{85}\\x{a0}]*=[\\s\\x0b\\x1c-\\x1f\\x{85}\\x{a0}]*([0-9]+)")

// latin1 decodes raw HTTP header bytes as ISO-8859-1.
func latin1(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		b.WriteRune(rune(s[i]))
	}
	return b.String()
}

// headerRate parses the PCM sample rate from X-Audio-Sample-Rate or the Content-Type rate parameter, clamping to math.MaxInt.
func headerRate(h http.Header) (int, bool) {
	var raw string
	if values := h.Values("X-Audio-Sample-Rate"); len(values) > 0 {
		raw = latin1(strings.Join(values, ", "))
	} else {
		m := contentRate().FindStringSubmatch(latin1(strings.Join(h.Values("Content-Type"), ", ")))
		if m == nil {
			return 0, false
		}
		raw = m[1]
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) || n <= 0 {
		return 0, false
	}
	return int(min(n, math.MaxInt)), true
}

// stream opens a streaming PCM response for text, preferring any sample rate reported by the server over the configured rate.
func stream(ctx context.Context, job *speech.Job, text string) (*speech.PCM, error) {
	rate := job.Config.GetInt(config.PCMSampleRate)
	if rate <= 0 {
		log.Warn().Msgf("Invalid tts.openai.pcm_sample_rate %d; using %d Hz", rate, config.DefaultRate)
		rate = config.DefaultRate
	}
	c, client, err := speaker(job)
	if err != nil {
		return nil, err
	}
	var response *http.Response
	_, err = c.Attempt(ctx, job, speechModel, func(model string) error {
		voice := c.Voice(ctx, job, config.TTSVoice, model)
		return c.Speak(ctx, job, model, voice, job.Text(config.TTSVoice, "") == "", text, "", func(ctx context.Context, voice, text, _ string) error {
			body := map[string]any{"model": model, "voice": voice, "input": text, "response_format": "pcm"}
			for name, value := range extra(job) {
				body[name] = value
			}
			opened, err := client.SpeechStream(ctx, body, nil)
			if err == nil {
				response = opened
			}
			return err
		})
	})
	if err != nil {
		return nil, err
	}
	if reported, ok := headerRate(response.Header); ok && reported != rate {
		log.Info().Msgf("TTS server reported %d Hz PCM instead of %d Hz; using server rate", reported, rate)
		rate = reported
	}
	return &speech.PCM{Rate: rate, Chunks: speech.Chunks(response.Body, 64<<10, false)}, nil
}

// listenRoute resolves the API key and base URL for OpenAI transcription.
func listenRoute(job *speech.Job) (string, string, error) {
	return route(job, config.STTBaseURL, "Speech to text")
}

// listener returns the model catalog and transcription client for OpenAI.
func listener(job *speech.Job) (compatible.Catalog, speech.OpenAI, error) {
	key, base, err := listenRoute(job)
	if err != nil {
		return compatible.Catalog{}, speech.OpenAI{}, err
	}
	client, err := hearer(job, key, base)
	if err != nil {
		return compatible.Catalog{}, speech.OpenAI{}, err
	}
	return compatible.Catalog{Service: config.Name, Base: base, Key: key, Headers: client.Headers, KeyAdvice: client.KeyAdvice}, client, nil
}

// hearer builds the OpenAI transcription client with the OpenAI retry and timeout settings and the OpenAI attribution headers.
func hearer(job *speech.Job, key, base string) (speech.OpenAI, error) {
	headers, err := attributed(job, base)
	if err != nil {
		return speech.OpenAI{}, err
	}
	client := compatible.Client(job, key, base, job.Config.GetInt(config.MaxRetries),
		time.Duration(job.Seconds(config.Timeout, time.Second)*float64(time.Second)), headers)
	client.KeyAdvice = keyAdvice(key, base)
	return client, nil
}

// attributed returns OpenAI organization, project, and custom headers when targeting the OpenAI host.
func attributed(job *speech.Job, base string) (map[string]string, error) {
	if !httpx.BaseHostMatches(strs.Filled(base, openaiprovider.BaseURL), openaiprovider.Host) {
		return nil, nil
	}
	spec := provider.Spec{HeaderSources: openaiprovider.Headers}
	additions, err := spec.Additional(job.Config.View(providerconfig.Key).View(openaiprovider.Name), strs.Filled(base, openaiprovider.BaseURL), true, false)
	if err != nil {
		return nil, err
	}
	return additions.Header(), nil
}

func transcribe(ctx context.Context, job *speech.Job, path string, hints speech.Hints) speech.Transcript {
	r := speech.Recognizer{Name: config.Name}
	c, client, err := listener(job)
	if err != nil {
		return r.Failure(err.Error())
	}
	ask := transcriber
	ask.Start, ask.Fits = hints.Model, compatible.Speaking(hints.Language)
	model, err := c.Transcriber(ctx, job, client, ask)
	if err != nil {
		return r.Failure(err.Error())
	}
	t := job.OpenAITranscribe(ctx, r, client, path, model, hints, config.Name, c.Taught(speech.KindTranscription))
	if t.Success {
		c.Worked(job, speech.KindTranscription, model)
	}
	return t
}
