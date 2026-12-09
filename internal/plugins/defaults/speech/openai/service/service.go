// Package service speaks and transcribes through OpenAI and through the servers that copy OpenAI's audio API.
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
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Where an OpenAI key is made
const link = "https://platform.openai.com/api-keys"

// noKey is the message for a missing key. OpenAI's speech key is kept only in the keys file.
const noKey = "OpenAI needs an API key. Give it one in Settings › Voice › %s › OpenAI, which keeps it in your keys file as " + speech.OpenAIAudioKey + "."

// Model choices for speech, transcription and live transcription.
var (
	speechModel   = Ask{Setting: config.TTSModel, Kind: speech.KindSpeech, What: "speech model"}
	transcriber   = Ask{Setting: config.STTModel, Kind: speech.KindTranscription, What: "transcription model"}
	realtimeModel = Ask{Setting: config.StreamingModel, Kind: speech.KindRealtime, What: "live transcription model"}
)

func Register(registry *speech.Registry) {
	setup := speech.Setup{Keys: []string{speech.OpenAIAudioKey, "OPENAI_API_KEY"}, SignIn: "openai", Link: link, Badge: "paid"}
	registry.Register(speech.Services{
		Speakers: []speech.Voice{{
			Name: config.Name, Title: "OpenAI TTS", About: "Natural voices, needs an OpenAI API key",
			Ready:      func(job *speech.Job) bool { _, _, err := speakRoute(job); return err == nil },
			Limit:      limit,
			Synthesize: synthesize,
			Stream: &speech.Stream{Rank: 3, Label: "OpenAI streaming TTS", Ready: func(job *speech.Job) bool { _, _, err := speakRoute(job); return err == nil },
				Open: stream},
			Opus:  speech.NativeOpus,
			Setup: setup,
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
			Name: config.Name, Title: "OpenAI", About: "Accurate speech to text, needs an OpenAI API key", Cloud: true, Rank: 4,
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
			Setup:      setup,
			Choices: []speech.Choices{
				speech.Offered(config.STTModel, offered(listener, speech.KindTranscription), nil),
				speech.Offered(config.StreamingModel, offered(listener, speech.KindRealtime), nil),
			},
		}},
	})
}

// offered returns a picker reader that lists the kind's models at the route's address.
func offered(route func(job *speech.Job) (Catalog, speech.OpenAI, error), kind string) func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
	return func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
		c, _, err := route(job)
		if err != nil {
			return nil, err
		}
		return c.Offer(ctx, job, kind)
	}
}

// limit returns the per-request text limit that refusals taught for the current speech model. It is 0 until a refusal states one.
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

// speakRoute returns the key and address for OpenAI speech: the voice key from the keys file, then the OpenAI key or account, and no key
// for a server on a private address. Without a key, the error says where to add a key.
func speakRoute(job *speech.Job) (string, string, error) {
	base := job.Text(config.TTSBaseURL, "")
	if key := job.OpenAIKey(); key != "" {
		return key, base, nil
	}
	if private(base) {
		return keyless, base, nil
	}
	return "", "", speech.Misconfigured(fmt.Sprintf(noKey, "Text to speech"))
}

// speaker returns the model listing and the client for OpenAI speech.
func speaker(job *speech.Job) (Catalog, speech.OpenAI, error) {
	key, base, err := speakRoute(job)
	if err != nil {
		return Catalog{}, speech.OpenAI{}, err
	}
	headers, err := attributed(job, base)
	if err != nil {
		return Catalog{}, speech.OpenAI{}, err
	}
	client := speech.SpeechClient(job.Config.Getenv, key, base)
	client.Headers = headers
	return Catalog{Service: config.Name, Base: base, Key: key, Headers: headers}, client, nil
}

// Extra returns the extra request fields that OpenAI compatible speech servers accept: the language as lang_code, and the consent
// statement for a cloned voice.
func Extra(job *speech.Job) map[string]any {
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
					Instructions: request.Instructions, Extra: Extra(job)})
			})
	})
	return request.Path, err
}

// contentRate matches the rate parameter in a content type, with any white space a header can contain.
var contentRate = regexp.MustCompile("(?i)(?:^|[;\\s\\x0b\\x1c-\\x1f\\x{85}\\x{a0}])rate[\\s\\x0b\\x1c-\\x1f\\x{85}\\x{a0}]*=[\\s\\x0b\\x1c-\\x1f\\x{85}\\x{a0}]*([0-9]+)")

// latin1 decodes header bytes as Latin-1 text, the way HTTP clients decode header values.
func latin1(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		b.WriteRune(rune(s[i]))
	}
	return b.String()
}

// headerRate returns the PCM sample rate that an OpenAI compatible server reports in X-Audio-Sample-Rate or in its content type's rate
// parameter. A rate above the largest int becomes the largest int.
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

// stream opens a sentence's speech in PCM while OpenAI generates it. A rate that the server reports wins over the configured rate.
func stream(ctx context.Context, job *speech.Job, text string) (*speech.PCM, error) {
	rate := job.Config.GetInt(config.PCMSampleRate)
	if rate <= 0 {
		log.Warn().Msgf("tts.openai.pcm_sample_rate %d is not a rate, so %d Hz is used", rate, config.DefaultRate)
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
			for name, value := range Extra(job) {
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
		log.Info().Msgf("The TTS endpoint reports %d Hz PCM instead of %d Hz, so its rate is used", reported, rate)
		rate = reported
	}
	return &speech.PCM{Rate: rate, Chunks: speech.Chunks(response.Body, 64<<10, false)}, nil
}

// private reports whether an address is this machine, a private network or a LAN name, where a server does not need a key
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

// listenRoute returns the key and address for OpenAI transcription. The voice key from the keys file goes to the configured endpoint, and a
// private endpoint is called without a key. In every other case, the OpenAI key or account goes to the configured endpoint when
// STT_OPENAI_BASE_URL set it, and to OpenAI when it did not.
func listenRoute(job *speech.Job) (string, string, error) {
	base := job.Text(config.STTBaseURL, "")
	switch key := job.Getenv(speech.OpenAIAudioKey); {
	case key != "":
		return key, base, nil
	case private(base):
		return keyless, base, nil
	}
	if key := job.KeyAuth("OPENAI_API_KEY", provider.AuthAPIKey, "openai"); key != "" {
		if _, setting, ok := job.Config.Setting(config.STTBaseURL); ok {
			if source, _ := job.Config.Source(setting); source == configapi.FromEnvironment {
				return key, base, nil
			}
		}
		return key, speech.OpenAIBase, nil
	}
	return "", "", speech.Misconfigured(fmt.Sprintf(noKey, "Speech to text"))
}

// listener returns the model listing and the client for OpenAI transcription.
func listener(job *speech.Job) (Catalog, speech.OpenAI, error) {
	key, base, err := listenRoute(job)
	if err != nil {
		return Catalog{}, speech.OpenAI{}, err
	}
	client, err := Client(job, key, base)
	if err != nil {
		return Catalog{}, speech.OpenAI{}, err
	}
	return Catalog{Service: config.Name, Base: base, Key: key, Headers: client.Headers}, client, nil
}

// Client returns a transcription client for an OpenAI compatible service, such as OpenAI, Groq or DeepInfra. Its retries and time limit
// come from the OpenAI transcription settings, and it uses the profile's proxy and certificate authorities. It fails when a header for
// OpenAI's own host can't be sent, because every request to that host needs it.
func Client(job *speech.Job, key, base string) (speech.OpenAI, error) {
	headers, err := attributed(job, base)
	if err != nil {
		return speech.OpenAI{}, err
	}
	return speech.OpenAI{Key: key, BaseURL: base, Retries: job.Config.GetInt(config.MaxRetries),
		Timeout: time.Duration(job.Seconds(config.Timeout, time.Second) * float64(time.Second)), Env: job.Config.Getenv,
		Headers: headers}, nil
}

// attributed returns the headers for speech requests to OpenAI's own host: the organization and project from the OpenAI provider's
// settings, otherwise from OPENAI_ORG_ID and OPENAI_PROJECT_ID, plus the provider's own Headers. Other services do not get any headers. It fails
// for a value that can't be sent, because the provider's own routes are refused with the same value.
func attributed(job *speech.Job, base string) (map[string]string, error) {
	if !httpx.BaseHostMatches(strs.Filled(base, speech.OpenAIBase), openaiprovider.Host) {
		return nil, nil
	}
	spec := provider.Spec{HeaderSources: openaiprovider.Headers}
	additions, err := spec.Additional(job.Config.View(providerconfig.Key).View(openaiprovider.Name), strs.Filled(base, speech.OpenAIBase), true, false)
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
	ask.Start, ask.Fits = hints.Model, Speaking(hints.Language)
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

// Speaking returns a test that a row hears the language. It is nil when the language is empty.
func Speaking(language string) func(speech.Row) bool {
	if language == "" {
		return nil
	}
	return func(row speech.Row) bool { return row.Speaks(language) }
}
