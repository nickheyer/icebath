// Package service implements text-to-speech and transcription for OpenAI and OpenAI-compatible audio APIs.
package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	configapi "github.com/nickheyer/icebath/v2/internal/config"
	openaiprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/openai/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/compatible"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// link is the OpenAI API key management URL.
const link = "https://platform.openai.com/api-keys"

// noKey is the configuration error shown when no OpenAI API key is available.
const noKey = "OpenAI requires an API key. Configure it in Settings › Voice › %s › OpenAI (stored in your keys file as " + config.AudioKeyEnv + ")."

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

// audioKey returns the OpenAI audio API key from AudioKeyEnv, KeyEnv, or a connected OpenAI account.
func audioKey(job *speech.Job) string {
	if key := job.Getenv(config.AudioKeyEnv); key != "" {
		return key
	}
	return job.KeyAuth(config.KeyEnv, provider.AuthAPIKey, config.Name)
}

// speakRoute resolves the API key and base URL for OpenAI TTS, sending the main OpenAI key only to OpenAI hosts.
func speakRoute(job *speech.Job) (string, string, error) {
	base := job.Text(config.TTSBaseURL, openaiprovider.BaseURL)
	if dedicated := strings.TrimSpace(job.Getenv(config.AudioKeyEnv)); dedicated != "" {
		return dedicated, base, nil
	}
	if httpx.BaseHostMatches(base, openaiprovider.Host) {
		if key := audioKey(job); key != "" {
			return key, base, nil
		}
	}
	if private(base) || !httpx.BaseHostMatches(base, openaiprovider.Host) {
		return compatible.Keyless, base, nil
	}
	return "", "", speech.Misconfigured(fmt.Sprintf(noKey, "Text to speech"))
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
	client.Headers = headers
	return compatible.Catalog{Service: config.Name, Base: base, Key: key, Headers: headers}, client, nil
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

// contentRate matches the rate parameter in a Content-Type header.
var contentRate = regexp.MustCompile("(?i)(?:^|[;\\s\\x0b\\x1c-\\x1f\\x{85}\\x{a0}])rate[\\s\\x0b\\x1c-\\x1f\\x{85}\\x{a0}]*=[\\s\\x0b\\x1c-\\x1f\\x{85}\\x{a0}]*([0-9]+)")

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
		m := contentRate.FindStringSubmatch(latin1(strings.Join(h.Values("Content-Type"), ", ")))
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

// private reports whether address points to localhost, a LAN hostname, or a private IP range.
func private(address string) bool {
	parsed, err := url.Parse(address)
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".lan") || strings.HasSuffix(host, ".internal") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && web.Private(addr)
}

// listenRoute resolves the API key and base URL for OpenAI transcription, sending the main OpenAI key to a custom URL only when
// STT_OPENAI_BASE_URL is set.
func listenRoute(job *speech.Job) (string, string, error) {
	base := job.Text(config.STTBaseURL, openaiprovider.BaseURL)
	switch key := job.Getenv(config.AudioKeyEnv); {
	case key != "":
		return key, base, nil
	case private(base):
		return compatible.Keyless, base, nil
	}
	if key := job.KeyAuth(config.KeyEnv, provider.AuthAPIKey, config.Name); key != "" {
		if _, setting, ok := job.Config.Setting(config.STTBaseURL); ok {
			if source, _ := job.Config.Source(setting); source == configapi.FromEnvironment {
				return key, base, nil
			}
		}
		return key, openaiprovider.BaseURL, nil
	}
	return "", "", speech.Misconfigured(fmt.Sprintf(noKey, "Speech to text"))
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
	return compatible.Catalog{Service: config.Name, Base: base, Key: key, Headers: client.Headers}, client, nil
}

// hearer builds the OpenAI transcription client with the OpenAI retry and timeout settings and the OpenAI attribution headers.
func hearer(job *speech.Job, key, base string) (speech.OpenAI, error) {
	headers, err := attributed(job, base)
	if err != nil {
		return speech.OpenAI{}, err
	}
	return compatible.Client(job, key, base, job.Config.GetInt(config.MaxRetries),
		time.Duration(job.Seconds(config.Timeout, time.Second)*float64(time.Second)), headers), nil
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
