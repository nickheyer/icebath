// Package service implements xAI text-to-speech and speech-to-text services.
package service

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/xai/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/speech/compatible"
	"github.com/lotekrelay/icebath/v2/internal/speech/listing"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Message displayed when xAI credentials are missing.
const noCredentials = "xAI requires an API key or Grok sign-in. Add an API key in /settings " + config.TTS + " or /settings " + config.STT +
	", or sign in to xAI with /providers."

// Supported xAI playback speed bounds.
const (
	slowest = 0.7
	fastest = 1.5
)

// textCap is the default per-request character limit for xAI TTS before a refusal teaches a lower limit.
const textCap = 60000

// uploadCap is the per-upload byte limit for xAI transcription.
const uploadCap = 500 << 20

// User-Agent header sent to xAI, made on first use.
var agent = sync.OnceValue(func() string { return provider.UserAgent("Icebath-Agent") })

func Register(registry *speech.Registry) {
	setup := speech.Setup{Keys: []string{config.KeyEnv}, SignIn: config.Lender, Link: "https://console.x.ai"}
	speaks := func(job *speech.Job) bool { _, ok := credential(job, true); return ok }
	registry.Register(speech.Services{
		Speakers: []speech.Voice{{
			Name: config.Name, Title: "xAI TTS", About: "Expressive voices, needs an xAI API key or a Grok sign-in",
			Ready: speaks,
			Limit: func(job *speech.Job) int {
				if learned := job.Learned(catalog(job).Site(), "").Chars; learned > 0 {
					return learned
				}
				return textCap
			},
			Synthesize: synthesize,
			Stream:     &speech.Stream{Rank: 4, Label: "xAI streaming TTS", Ready: speaks, Open: stream},
			Opus:       speech.TranscodedOpus,
			Setup:      setup,
			Choices: []speech.Choices{speech.Offered(config.VoiceID, func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
				return job.Rows(ctx, voices(job), false)
			}, nil)},
		}},
		Recognizing: []speech.Recognizer{{
			Name: config.Name, Title: "xAI", About: "Speech to text, needs an xAI API key or a Grok sign-in", Cloud: true, Rank: 6,
			Label: "xAI STT", Detected: "xAI STT API", Warning: "STT provider 'xai' configured but no xAI credentials are available",
			Missing: func(_ context.Context, job *speech.Job) string {
				if _, _, ok := listener(job); !ok {
					return noCredentials
				}
				return ""
			},
			Model: func(job *speech.Job, model string) string {
				return strs.Filled(strings.TrimSpace(model), job.Text(config.STTModel, ""))
			},
			Language:   func(job *speech.Job) string { return job.Text(config.STTLanguage, "") },
			Limit:      func(context.Context, *speech.Job, string) speech.Limit { return speech.Limit{Bytes: uploadCap} },
			Transcribe: transcribe,
			Live:       live,
			Direct:     direct,
			Setup:      setup,
			Choices: []speech.Choices{speech.Offered(config.STTModel, func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
				return job.Rows(ctx, transcribers, false)
			}, nil)},
		}},
	})
}

// transcribers caches transcription models learned from xAI 4xx model-refusal responses.
var transcribers = speech.List{Service: config.Name, Name: "transcription taught"}

// catalog returns the refusal cache for xAI TTS requests.
func catalog(job *speech.Job) compatible.Catalog {
	return compatible.Catalog{Service: config.Name, Base: speakBase(job)}
}

// taught records accepted models and duration/byte limits from xAI 4xx refusal responses.
func taught(job *speech.Job, model string, refusal listing.Refusal) {
	if refusal.Status < 400 || refusal.Status >= 500 {
		return
	}
	if compatible.Concerns(refusal, "model") && len(refusal.Accepted) > 0 {
		job.Taught(transcribers, speech.KindTranscription, refusal.Accepted)
	}
	if seconds, isTime := refusal.Seconds(); isTime {
		job.Learn(config.Name, model, func(learned *speech.Row) { learned.Seconds = seconds })
	} else if size, isSize := refusal.Bytes(); isSize {
		job.Learn(config.Name, model, func(learned *speech.Row) { learned.Bytes = size })
	}
}

// voices lists built-in xAI TTS voices and paginated custom account voices.
func voices(job *speech.Job) speech.List {
	base := speakBase(job)
	bearer, _ := credential(job, true)
	return speech.List{Service: config.Name, Name: "voices", Source: []string{base, bearer.Source}, Fresh: 6 * time.Hour,
		Read: func(ctx context.Context) ([]speech.Row, error) {
			bearer, ok := credential(job, true)
			if !ok || bearer.Key == "" {
				return nil, speech.Misconfigured(noCredentials)
			}
			headers := map[string]string{"Authorization": "Bearer " + bearer.Key, "User-Agent": agent(), "Accept": "application/json"}
			address := base + "/tts/voices"
			reply, err := listing.Get(ctx, job.Config.Getenv, address, headers)
			if err != nil {
				return nil, err
			}
			rows, ok := voiceRows(reply)
			if !ok {
				return nil, listing.Unexpected(config.Name, address, reply)
			}
			token := ""
			for range 100 {
				query := url.Values{"limit": {"1000"}}
				if token != "" {
					query.Set("pagination_token", token)
				}
				address := base + "/custom-voices?" + query.Encode()
				reply, err := listing.Get(ctx, job.Config.Getenv, address, headers)
				if err != nil {
					log.Debug().Err(err).Msg("Could not list custom xAI voices; returning built-in voices only")
					break
				}
				own, ok := voiceRows(reply)
				if !ok {
					listing.Unexpected(config.Name, address, reply)
					break
				}
				rows = append(rows, own...)
				object, _ := reply.(map[string]any)
				if token = listing.Text(object["pagination_token"]); token == "" {
					break
				}
			}
			return rows, nil
		}}
}

// voiceRows parses xAI voice entries from a /tts/voices or /custom-voices response.
func voiceRows(reply any) ([]speech.Row, bool) {
	object, _ := reply.(map[string]any)
	items, ok := object["voices"].([]any)
	if !ok {
		return nil, false
	}
	var rows []speech.Row
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		row := speech.Row{About: listing.Text(item["description"]), Gender: listing.Text(item["gender"])}
		row.ID, row.Title, row.Kind = listing.Text(item["voice_id"]), listing.Text(item["name"]), speech.KindVoice
		if language := listing.Text(item["language"]); language != "" {
			row.Languages = []string{language}
		}
		for _, style := range []string{listing.Text(item["tone"]), listing.Text(item["accent"]), listing.Text(item["use_case"])} {
			if style != "" {
				row.Styles = append(row.Styles, style)
			}
		}
		if row.ID != "" {
			rows = append(rows, row)
		}
	}
	return rows, true
}

// xAI speech tags: inline tags and wrapping tags.
var (
	inline   = []string{"pause", "long-pause", "hum-tune", "laugh", "chuckle", "giggle", "cry", "tsk", "tongue-click", "lip-smack", "breath", "inhale", "exhale", "sigh"}
	wrapping = []string{"soft", "whisper", "loud", "build-intensity", "decrease-intensity", "higher-pitch", "lower-pitch", "slow", "fast", "sing-song", "singing",
		"laugh-speak", "emphasis"}
)

// Speech tag, first sentence and whitespace patterns, compiled on first use.
var (
	speechTag = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)(\[(?:` + strings.Join(inline, "|") + `)\]|</?(?:` + strings.Join(wrapping, "|") + `)>)`)
	})
	firstSentence = sync.OnceValue(func() *regexp2.Regexp {
		return regexp2.MustCompile(`(?s)^(.{12,120}?[.!?\u2026])\s+(?=\S)`, regexp2.None)
	})
	paragraphBreak = lazyRegexp(`\n\s*\n+`)
	lineBreak      = lazyRegexp(`\s*\n\s*`)
	multiSpace     = lazyRegexp(`\s{2,}`)
)

// tagged inserts pause tags at paragraph breaks and after the first sentence, then applies expressive tags via the speech tags model if none exist.
func tagged(ctx context.Context, job *speech.Job, text string) string {
	clean := strings.TrimSpace(text)
	if clean == "" {
		return text
	}
	local := lineBreak().ReplaceAllString(paragraphBreak().ReplaceAllString(clean, " [pause] "), " ")
	tags := speechTag()
	if !tags.MatchString(local) {
		if replaced, err := firstSentence().Replace(local, "$1 [pause] ", -1, 1); err == nil {
			local = replaced
		}
	}
	local = strings.TrimSpace(multiSpace().ReplaceAllString(local, " "))
	if tags.MatchString(clean) {
		return local
	}
	system := "You rewrite transcripts for the xAI /v1/tts endpoint by inserting expressive speech tags.\n\n" +
		"Valid inline tags (use as `[tag]`): " + strings.Join(inline, ", ") + ".\n" +
		"Valid wrapping tags (use as `[tag]...[/tag]`): " + strings.Join(wrapping, ", ") + ".\n\n" +
		speech.TagRules("- Use inline `[tag]` for short modifiers (laughs, sighs, pause, etc.).\n"+
			"- Use wrapping `[tag]...[/tag]` for sustained effects (whisper, soft, slow, fast, loud, etc.).\n"+
			"- Do not use angle-bracket tags like `<tag>...</tag>`. xAI uses BBCode-style closing tags with `[/tag]`.\n"+
			"- Do not use SSML.\n")
	return job.Tagged(ctx, system, "TRANSCRIPT TO TAG:\n"+local, local, "xAI TTS", "locally-tagged text", zerolog.DebugLevel)
}

// speakBase resolves the xAI TTS base URL from OAuth credentials, config, or XAI_BASE_URL.
func speakBase(job *speech.Job) string {
	bearer, _ := credential(job, true)
	var base string
	switch {
	case bearer.OAuth:
		base = bearer.BaseURL
	case job.Text(config.TTSBaseURL, "") != "":
		base = job.Text(config.TTSBaseURL, "")
	default:
		base = strs.Filled(bearer.BaseURL, job.Getenv("XAI_BASE_URL"))
	}
	return strings.TrimRight(strs.Filled(strings.TrimSpace(base), config.DefaultBase), "/")
}

// synthesize calls the xAI TTS endpoint to generate MP3 or WAV audio.
func synthesize(ctx context.Context, job *speech.Job, request speech.Request) (string, error) {
	bearer, ok := credential(job, true)
	if !ok || bearer.Key == "" {
		return "", speech.Misconfigured(noCredentials)
	}
	text := request.Text
	if job.Config.GetBool(config.AutoSpeechTags) {
		text = tagged(ctx, job, text)
	}
	speed, set := job.Speed(request, config.Speed)
	speed = math.Max(slowest, math.Min(fastest, speed))
	base := speakBase(job)
	rate, bits := job.Config.GetInt(config.SampleRate), job.Config.GetInt(config.BitRate)
	voice := job.Text(config.VoiceID, "")
	err := catalog(job).Speak(ctx, job, "", voice, false, text, request.Path, func(ctx context.Context, voice, text, path string) error {
		codec := "mp3"
		if strings.HasSuffix(path, ".wav") {
			codec = "wav"
		}
		payload := map[string]any{"text": text, "language": job.Text(config.TTSLanguage, config.DefaultLanguage)}
		if voice != "" {
			payload["voice_id"] = voice
		}
		if codec != "mp3" || rate != config.DefaultRate || bits != config.DefaultBitRate {
			format := map[string]any{"codec": codec}
			if rate != 0 {
				format["sample_rate"] = rate
			}
			if codec == "mp3" && bits != 0 {
				format["bit_rate"] = bits
			}
			payload["output_format"] = format
		}
		if set && speed != 1 {
			payload["speed"] = speed
		}
		if boost, ok := latency(job); ok && boost != 0 {
			payload["optimize_streaming_latency"] = boost
		}
		if job.Config.GetBool(config.TextNormalization) {
			payload["text_normalization"] = true
		}
		response, err := speech.PostJSON(ctx, job.Config.Getenv, base+"/tts", payload, map[string]string{"Authorization": "Bearer " + bearer.Key, "User-Agent": agent()})
		if err != nil {
			return err
		}
		if err := speech.Failed(response); err != nil {
			return err
		}
		_, err = speech.Save(response, path, "xAI TTS")
		return err
	})
	return request.Path, err
}

// latency returns the configured xAI streaming latency boost level.
func latency(job *speech.Job) (int, bool) {
	boost := job.Config.GetInt(config.Latency)
	return boost, boost > 0
}

// listener resolves the xAI STT credentials and base URL from XAI_API_KEY or Grok OAuth.
func listener(job *speech.Job) (web.Bearer, string, bool) {
	if key := job.Getenv(config.KeyEnv); key != "" {
		base := strings.TrimRight(strs.Filled(job.Getenv("XAI_BASE_URL"), config.DefaultBase), "/")
		return web.Bearer{Key: key, BaseURL: base, Source: "xai"}, base, true
	}
	bearer, ok := credential(job, false)
	return bearer, bearer.BaseURL, ok && bearer.Key != ""
}

// address resolves the xAI STT base URL from OAuth credentials or config.
func address(job *speech.Job, bearer web.Bearer) string {
	base := bearer.BaseURL
	if !bearer.OAuth {
		base = strs.Filled(job.Text(config.STTBaseURL, ""), base)
	}
	return strings.TrimRight(strs.Filled(strings.TrimSpace(base), config.DefaultBase), "/")
}

func transcribe(ctx context.Context, job *speech.Job, path string, hints speech.Hints) speech.Transcript {
	r := speech.Recognizer{Name: config.Name}
	if hints.Prompt != "" {
		speech.PromptIgnored("STT provider 'xai'")
	}
	bearer, _, ok := listener(job)
	if !ok {
		return r.Failure(noCredentials)
	}
	var parts []speech.Part
	if hints.Model != "" {
		parts = append(parts, speech.Part{Name: "model", Value: hints.Model})
	}
	if hints.Language != "" {
		parts = append(parts, speech.Part{Name: "language", Value: hints.Language})
		if job.Config.GetBool(config.Format) {
			parts = append(parts, speech.Part{Name: "format", Value: "true"})
		}
	}
	if job.Config.GetBool(config.Diarize) {
		parts = append(parts, speech.Part{Name: "diarize", Value: "true"})
	}
	parts = append(parts, speech.Part{Name: "file", File: path})
	send := func(b web.Bearer) (*http.Response, error) {
		return speech.Upload(ctx, job.Config.Getenv, address(job, b)+"/stt", parts, map[string]string{"Authorization": "Bearer " + b.Key, "User-Agent": agent()}, 120*time.Second)
	}
	response, err := send(bearer)
	if err == nil && (response.StatusCode == 401 || response.StatusCode == 403) && bearer.OAuth {
		status := response.StatusCode
		log.Info().Msgf("xAI STT received HTTP %d; refreshing OAuth credentials and retrying once", status)
		if rerr := renew(ctx, job); rerr != nil {
			log.Warn().Msgf("xAI STT OAuth refresh-and-retry after HTTP %d failed: %v", status, rerr)
		} else if renewed, ok := credential(job, false); ok && renewed.Key != "" && renewed.Key != bearer.Key {
			if retried, rerr := send(renewed); rerr == nil {
				response.Body.Close()
				response = retried
			} else {
				log.Warn().Msgf("xAI STT OAuth refresh-and-retry after HTTP %d failed: %v", status, rerr)
			}
		}
	}
	if err == nil && response.StatusCode >= 400 {
		failure := speech.Failed(response)
		refusal, _ := speech.Refusal(failure)
		taught(job, hints.Model, refusal)
		return r.Failure(fmt.Sprintf("xAI STT API error (HTTP %d): %s", refusal.Status, speech.Readable(refusal.Message)))
	}
	detail := func(body map[string]any) string { return httpx.Message(body) }
	text := func(body map[string]any) (string, error) {
		value, ok := body["text"]
		if !ok {
			return "", nil
		}
		s, isText := value.(string)
		if !isText {
			return "", fmt.Errorf("xAI transcription text is %s instead of string", speech.Kind(value))
		}
		return strings.TrimSpace(s), nil
	}
	transcript, body := r.Replied(response, err, path, "xAI STT", detail, text)
	if transcript.Success {
		language := any(hints.Language)
		if value, ok := body["language"]; ok {
			language = value
		}
		duration, _ := body["duration"].(float64)
		log.Info().Msgf("Transcribed %s via xAI STT (lang=%s, %.1fs audio, %d chars)", filepath.Base(path), speech.Text(language),
			duration, utf8.RuneCountInString(transcript.Text))
	}
	return transcript
}
