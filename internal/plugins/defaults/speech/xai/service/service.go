// xAI's voices and transcription, through the xAI key or the Grok sign-in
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
	"time"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	openaiservice "github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/openai/service"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/xai/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// noCredentials is the message for missing xAI credentials.
const noCredentials = "xAI needs an API key or a Grok sign-in. Give it one in Settings › Voice, on its page under Speech to text or Text to speech."

// Speeds xAI takes
const (
	slowest = 0.7
	fastest = 1.5
)

// textCap is the per-request text limit in xAI's text to speech documentation. The endpoint does not take a model, so the limit is the
// same for every request until a refusal teaches a lower limit.
const textCap = 60000

// uploadCap is the per-upload limit in xAI's transcription documentation, the same for every request.
const uploadCap = 500 << 20

// agent is the User-Agent header sent to xAI.
var agent = provider.UserAgent("Icebath-Agent")

func Register(registry *speech.Registry) {
	setup := speech.Setup{Keys: []string{config.KeyEnv}, SignIn: web.XAIOAuth, Link: "https://console.x.ai"}
	speaks := func(job *speech.Job) bool { _, ok := job.XAI(true); return ok }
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
			Setup:      setup,
			Choices: []speech.Choices{speech.Offered(config.STTModel, func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
				return job.Rows(ctx, transcribers, false)
			}, nil)},
		}},
	})
}

// transcribers lists the transcription models that xAI's refusals listed as accepted. xAI does not publish a model list, and a request
// without a model uses xAI's default model.
var transcribers = speech.List{Service: config.Name, Name: "transcription taught"}

// catalog returns the record for reading and saving xAI speech refusals. The text to speech endpoint does not take a model, so the
// refusals are saved for the service.
func catalog(job *speech.Job) openaiservice.Catalog {
	return openaiservice.Catalog{Service: config.Name, Base: speakBase(job)}
}

// taught saves the facts in a transcription refusal for the model: the accepted models, and the upload limits, so the recording is cut
// under the limits and sent again.
func taught(job *speech.Job, model string, refusal listing.Refusal) {
	if refusal.Status < 400 || refusal.Status >= 500 {
		return
	}
	if openaiservice.Concerns(refusal, "model") && len(refusal.Accepted) > 0 {
		job.Taught(transcribers, speech.KindTranscription, refusal.Accepted)
	}
	if seconds, isTime := refusal.Seconds(); isTime {
		job.Learn(config.Name, model, func(learned *speech.Row) { learned.Seconds = seconds })
	} else if size, isSize := refusal.Bytes(); isSize {
		job.Learn(config.Name, model, func(learned *speech.Row) { learned.Bytes = size })
	}
}

// voices lists xAI's voices at GET {base}/tts/voices, then the account's own voices at GET {base}/custom-voices, following its page
// tokens.
func voices(job *speech.Job) speech.List {
	base := speakBase(job)
	bearer, _ := job.XAI(true)
	return speech.List{Service: config.Name, Name: "voices", Source: []string{base, bearer.Source}, Fresh: 6 * time.Hour,
		Read: func(ctx context.Context) ([]speech.Row, error) {
			bearer, ok := job.XAI(true)
			if !ok || bearer.Key == "" {
				return nil, speech.Misconfigured(noCredentials)
			}
			headers := map[string]string{"Authorization": "Bearer " + bearer.Key, "User-Agent": agent, "Accept": "application/json"}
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
					log.Debug().Err(err).Msg("The xAI account's own voices could not be read, so only xAI's voices are listed")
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

// voiceRows reads an xAI voice listing: voices[], each with voice_id and name. ok is false for another reply shape.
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

// xAI speech tags: inline tags, and wrapping tags that go around words.
var (
	inline   = []string{"pause", "long-pause", "hum-tune", "laugh", "chuckle", "giggle", "cry", "tsk", "tongue-click", "lip-smack", "breath", "inhale", "exhale", "sigh"}
	wrapping = []string{"soft", "whisper", "loud", "build-intensity", "decrease-intensity", "higher-pitch", "lower-pitch", "slow", "fast", "sing-song", "singing",
		"laugh-speak", "emphasis"}
)

var (
	speechTag      = regexp.MustCompile(`(?i)(\[(?:` + strings.Join(inline, "|") + `)\]|</?(?:` + strings.Join(wrapping, "|") + `)>)`)
	firstSentence  = regexp2.MustCompile(`(?s)^(.{12,120}?[.!?\u2026])\s+(?=\S)`, regexp2.None)
	paragraphBreak = regexp.MustCompile(`\n\s*\n+`)
	lineBreak      = regexp.MustCompile(`\s*\n\s*`)
	multiSpace     = regexp.MustCompile(`\s{2,}`)
)

// Text with pauses tagged where paragraphs break and after the first sentence, then rewritten by the speech tags model with expressive
// tags when it carried none of its own
func tagged(ctx context.Context, job *speech.Job, text string) string {
	clean := strings.TrimSpace(text)
	if clean == "" {
		return text
	}
	local := lineBreak.ReplaceAllString(paragraphBreak.ReplaceAllString(clean, " [pause] "), " ")
	if !speechTag.MatchString(local) {
		if replaced, err := firstSentence.Replace(local, "$1 [pause] ", -1, 1); err == nil {
			local = replaced
		}
	}
	local = strings.TrimSpace(multiSpace.ReplaceAllString(local, " "))
	if speechTag.MatchString(clean) {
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

// speakBase returns the address for xAI speech: the sign-in's address, otherwise tts.xai.base_url, otherwise the key's address, otherwise
// the xAI default.
func speakBase(job *speech.Job) string {
	bearer, _ := job.XAI(true)
	var base string
	switch {
	case bearer.Source == web.XAIOAuth:
		base = bearer.BaseURL
	case job.Text(config.TTSBaseURL, "") != "":
		base = job.Text(config.TTSBaseURL, "")
	default:
		base = strs.Filled(bearer.BaseURL, job.Getenv("XAI_BASE_URL"))
	}
	return strings.TrimRight(strs.Filled(strings.TrimSpace(base), config.DefaultBase), "/")
}

// Speech through xAI's tts endpoint, MP3 unless the path asks for WAV. Without a voice set, xAI speaks with its own default voice
func synthesize(ctx context.Context, job *speech.Job, request speech.Request) (string, error) {
	bearer, ok := job.XAI(true)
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
		response, err := speech.PostJSON(ctx, job.Config.Getenv, base+"/tts", payload, map[string]string{"Authorization": "Bearer " + bearer.Key, "User-Agent": agent})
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

// latency returns the xAI latency boost, 1 or 2, and false while it is off.
func latency(job *speech.Job) (int, bool) {
	boost := job.Config.GetInt(config.Latency)
	return boost, boost > 0
}

// listener returns the bearer and address for xAI transcription: XAI_API_KEY from the environment at XAI_BASE_URL, otherwise the Grok
// sign-in.
func listener(job *speech.Job) (web.XAI, string, bool) {
	if key := job.Getenv(config.KeyEnv); key != "" {
		base := strings.TrimRight(strs.Filled(job.Getenv("XAI_BASE_URL"), config.DefaultBase), "/")
		return web.XAI{Key: key, BaseURL: base, Source: "xai"}, base, true
	}
	bearer, ok := job.XAI(false)
	return bearer, bearer.BaseURL, ok && bearer.Key != ""
}

// address returns the transcription address: the sign-in's address, otherwise stt.xai.base_url, otherwise the bearer's address, otherwise
// the xAI default.
func address(job *speech.Job, bearer web.XAI) string {
	base := bearer.BaseURL
	if bearer.Source != web.XAIOAuth {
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
	send := func(b web.XAI) (*http.Response, error) {
		return speech.Upload(ctx, job.Config.Getenv, address(job, b)+"/stt", parts, map[string]string{"Authorization": "Bearer " + b.Key, "User-Agent": agent}, 120*time.Second)
	}
	response, err := send(bearer)
	if err == nil && (response.StatusCode == 401 || response.StatusCode == 403) && bearer.Source == web.XAIOAuth {
		status := response.StatusCode
		log.Info().Msgf("xAI STT got HTTP %d, so the OAuth credentials are renewed and the request is tried once more", status)
		if rerr := job.RenewXAI(ctx); rerr != nil {
			log.Warn().Msgf("xAI STT OAuth refresh-and-retry after HTTP %d failed: %v", status, rerr)
		} else if renewed, ok := job.XAI(false); ok && renewed.Key != "" && renewed.Key != bearer.Key {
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
			return "", fmt.Errorf("xAI transcription text is %s instead of text", speech.Kind(value))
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
