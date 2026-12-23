// Package service provides Google Gemini text-to-speech with optional persona and audio-tag rewriting.
package service

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/ianaindex"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"

	googleconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/gemini/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/speech/listing"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// rate is the PCM sample rate in Hz returned by Gemini TTS.
const rate = 24000

// Metadata keys for Gemini model capabilities and learned API behavior.
const (
	// modalities marks models that rejected audio output or returned text instead.
	modalities = "responseModalities"
	// audioTags marks models that failed with audio tags and succeeded without them.
	audioTags = "audio_tags"
	// methods is the API field listing supported generation methods.
	methods = "supportedGenerationMethods"
	// ratio stores measured characters per token for a model.
	ratio = "chars_per_token"
)

// label is the service name used in unexpected-response logs.
const label = "Gemini"

// errNoAudio indicates a response contained text without audio.
var errNoAudio = errors.New("Gemini returned text without audio")

// apiError represents a Gemini TTS HTTP error response.
type apiError struct {
	Status int
	Detail string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("Gemini TTS API error (HTTP %d): %s", e.Status, e.Detail)
}

func Register(registry *speech.Registry) {
	ready := func(job *speech.Job) bool { return key(job) != "" }
	registry.Register(speech.Services{Speakers: []speech.Voice{{
		Name: config.Name, Title: "Google Gemini TTS", About: "Voices you can direct, needs a Gemini API key",
		Ready:      ready,
		Limit:      limit,
		Synthesize: synthesize,
		Stream:     &speech.Stream{Rank: 2, Label: "Gemini streaming TTS", Ready: ready, Open: stream},
		Opus:       speech.NativeOpus,
		Setup:      speech.Setup{Keys: []string{config.KeyEnv, config.GoogleKeyEnv}, SignIn: googleconfig.Name, Link: config.Link, Badge: "preview"},
		Choices: []speech.Choices{
			speech.Offered(config.Voice, func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
				return job.Rows(ctx, voices(job), false)
			}, nil),
			speech.Offered(config.Model, offered, nil)},
	}}})
}

// key returns the configured Google or Gemini API key.
func key(job *speech.Job) string {
	return strs.Filled(job.KeyAuth(config.KeyEnv, provider.AuthAPIKey, googleconfig.Name),
		job.KeyAuth(config.GoogleKeyEnv, provider.AuthAPIKey, googleconfig.Name))
}

// base returns the normalized Gemini API base URL.
func base(job *speech.Job) string {
	return googleconfig.Base(job.Text(config.BaseURL, ""))
}

// address builds the API URL for model and method, prepending models/ if omitted.
func address(job *speech.Job, model, method string) string {
	resource := model
	if !strings.Contains(model, "/") {
		resource = "models/" + model
	}
	return base(job) + "/" + resource + ":" + method
}

// models fetches paginated Gemini models with token limits and supported methods.
func models(job *speech.Job) speech.List {
	return speech.List{Service: config.Name, Name: "models", Source: []string{base(job), key(job)},
		Read: func(ctx context.Context) ([]speech.Row, error) {
			apiKey := key(job)
			if apiKey == "" {
				return nil, errors.New(config.KeyEnv + " is not set. Get a key at " + config.Link)
			}
			var rows []speech.Row
			token := ""
			for range 100 {
				query := url.Values{"pageSize": {"1000"}}
				if token != "" {
					query.Set("pageToken", token)
				}
				listed := base(job) + "/models?" + query.Encode()
				got, err := listing.Get(ctx, job.Config.Getenv, listed, map[string]string{"x-goog-api-key": apiKey})
				if err != nil {
					return nil, err
				}
				page, _ := got.(map[string]any)
				entries, ok := page["models"].([]any)
				if !ok {
					return nil, listing.Unexpected(label, listed, got)
				}
				for _, entry := range entries {
					model, _ := entry.(map[string]any)
					name := listing.Text(model["name"])
					if name == "" {
						return nil, listing.Unexpected(label, listed, got)
					}
					row := speech.Row{About: strs.Line(listing.Text(model["description"]))}
					row.ID, row.Title = name, listing.Text(model["displayName"])
					row.MaxInput, row.MaxOutput = int(listing.Whole(model["inputTokenLimit"])), int(listing.Whole(model["outputTokenLimit"]))
					for _, field := range []string{methods, "baseModelId", "version", "temperature", "maxTemperature", "topP", "topK", "thinking"} {
						if value, stated := model[field]; stated && value != nil {
							if row.Extra == nil {
								row.Extra = map[string]any{}
							}
							row.Extra[field] = value
						}
					}
					rows = append(rows, row)
				}
				if token = listing.Text(page["nextPageToken"]); token == "" {
					break
				}
			}
			return rows, nil
		}}
}

// voices returns the cached list of Gemini voices learned from API error responses.
func voices(job *speech.Job) speech.List {
	return speech.List{Service: config.Name, Name: speech.KindVoice, Source: []string{base(job), key(job)}}
}

// spoke reports whether model has previously returned audio on this profile.
func spoke(job *speech.Job, model string) bool {
	return slices.Contains(job.Learned(config.Name, model).Outputs, "audio")
}

// spoken marks model as audio-capable.
func spoken(job *speech.Job, model string) {
	learned := job.Learned(config.Name, model)
	if _, refused := learned.Refused[modalities]; slices.Contains(learned.Outputs, "audio") && !refused {
		return
	}
	job.Learn(config.Name, model, func(learned *speech.Row) {
		learned.Outputs = []string{"audio"}
		delete(learned.Refused, modalities)
	})
}

// mark records that model rejected a specific field or capability.
func mark(learned *speech.Row, field string) {
	if learned.Refused == nil {
		learned.Refused = map[string]string{}
	}
	learned.Refused[field] = ""
}

// offered lists generateContent-capable models that have not rejected audio, ordered with proven audio models first.
func offered(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
	rows, err := job.Rows(ctx, models(job), false)
	var known, untried []speech.Row
	for _, row := range rows {
		learned := job.Learned(config.Name, row.ID)
		if _, refused := learned.Refused[modalities]; refused {
			continue
		}
		if supported := listing.Texts(row.Extra[methods]); len(supported) > 0 && !slices.Contains(supported, "generateContent") {
			continue
		}
		if slices.Contains(learned.Outputs, "audio") {
			known = append(known, row)
		} else {
			untried = append(untried, row)
		}
	}
	return append(known, untried...), err
}

// chosenModel resolves the Model setting or selects the first proven audio model.
func chosenModel(ctx context.Context, job *speech.Job) (string, error) {
	return job.Choose(ctx, config.Model, models(job), func(row speech.Row) bool { return spoke(job, row.ID) }, "Gemini speech model")
}

// chosenVoice returns the Voice setting, the first learned voice, or "" to let Gemini pick.
func chosenVoice(ctx context.Context, job *speech.Job) string {
	if set := job.Text(config.Voice, ""); set != "" {
		return set
	}
	rows, _ := job.Rows(ctx, voices(job), false)
	if row, ok := speech.First(rows, nil); ok {
		return row.ID
	}
	return ""
}

// limit estimates the per-request character limit from learned error limits or token capacity, returning 0 if unknown.
func limit(job *speech.Job) int {
	ctx := job.Context()
	model, err := chosenModel(ctx, job)
	if err != nil {
		return 0
	}
	facts := job.Facts(ctx, models(job), model)
	if facts.Chars > 0 {
		return facts.Chars
	}
	if per := speech.Number(facts.Extra[ratio]); per > 0 && facts.MaxInput > 0 {
		return int(float64(facts.MaxInput) * per)
	}
	return 0
}

// contents wraps text in a Gemini contents payload.
func contents(text string) []any {
	return []any{map[string]any{"parts": []any{map[string]any{"text": text}}}}
}

// countTokens calls Gemini's countTokens endpoint for prompt.
func countTokens(ctx context.Context, job *speech.Job, apiKey, model, prompt string) (int, error) {
	target := address(job, model, "countTokens")
	response, err := speech.PostJSON(ctx, job.Config.Getenv, target, map[string]any{"contents": contents(prompt)}, headers(apiKey, target))
	if err != nil {
		return 0, err
	}
	if err := speech.Failed(response); err != nil {
		return 0, err
	}
	reply, err := speech.Object(response, "Gemini token count")
	if err != nil {
		return 0, err
	}
	total, ok := reply["totalTokens"].(float64)
	if !ok {
		return 0, listing.Unexpected(label, target, reply)
	}
	return int(total), nil
}

// measure checks prompt against the model's input token limit, caching chars-per-token ratios from countTokens.
func measure(ctx context.Context, job *speech.Job, apiKey, model, prompt string) error {
	facts := job.Facts(ctx, models(job), model)
	if facts.MaxInput <= 0 {
		return nil
	}
	chars := utf8.RuneCountInString(prompt)
	known := speech.Number(facts.Extra[ratio])
	tokens := 0
	near := known <= 0 || float64(chars) > 0.8*float64(facts.MaxInput)*known
	if near && slices.Contains(listing.Texts(facts.Extra[methods]), "countTokens") {
		counted, err := countTokens(ctx, job, apiKey, model, prompt)
		switch {
		case err != nil:
			log.Debug().Err(err).Msgf("Failed to count Gemini prompt tokens for %s", model)
		case counted > 0:
			tokens = counted
			if measured := float64(chars) / float64(counted); known <= 0 || measured < known {
				job.Learn(config.Name, model, func(learned *speech.Row) {
					if learned.Extra == nil {
						learned.Extra = map[string]any{}
					}
					learned.Extra[ratio] = measured
				})
			}
		}
	}
	if tokens == 0 && known > 0 {
		tokens = int(math.Ceil(float64(chars) / known))
	}
	if tokens > facts.MaxInput {
		return speech.Misconfigured(fmt.Sprintf("The Gemini speech prompt is about %d tokens, over the %d token input limit for %s. Shorten the persona, "+
			"or lower Text limit (%s) so long text is split into smaller requests.", tokens, facts.MaxInput, model, config.MaxTextLength))
	}
	return nil
}

// listedAfter matches accepted-value lists in Gemini error messages, compiled on first use.
var listedAfter = lazyRegexp(`(?i)\b(?:allowed|supported|available|valid|accepted|one of)\b[^:.]{0,40}:\s*(.+)$`)

// namesIn extracts accepted value names from a Gemini error response.
func namesIn(refused listing.Refusal) []string {
	if len(refused.Accepted) > 0 {
		return refused.Accepted
	}
	m := listedAfter().FindStringSubmatch(refused.Message)
	if m == nil {
		return nil
	}
	var out []string
	for _, part := range regexp.MustCompile(`\s*(?:,|;|\bor\b|\band\b)\s*`).Split(strings.TrimRight(strings.TrimSpace(m[1]), "."), -1) {
		part = strings.Trim(part, "`'\"[]() ")
		if part == "" {
			continue
		}
		if strings.ContainsAny(part, " \t") {
			return nil
		}
		if !slices.Contains(out, part) {
			out = append(out, part)
		}
	}
	if len(out) < 2 {
		return nil
	}
	return out
}

// judge inspects a 4xx/5xx error response, caches any learned model/voice/limit facts, and returns a retry voice if applicable.
func judge(job *speech.Job, model, voice string, refused listing.Refusal) (string, error) {
	lower := strings.ToLower(refused.Message)
	detail := cmp.Or(refused.Message, http.StatusText(refused.Status))
	if refused.Status >= 400 && refused.Status < 500 {
		switch {
		case strings.Contains(lower, "modalit"):
			job.Learn(config.Name, model, func(learned *speech.Row) {
				mark(learned, modalities)
				learned.Outputs = nil
			})
			return "", speech.Misconfigured(fmt.Sprintf("Gemini model %s does not support audio output: %s. Set Model (%s) to a speech-capable model.", model, detail,
				config.Model))
		case strings.Contains(lower, "voice"):
			names := namesIn(refused)
			job.Taught(voices(job), speech.KindVoice, names)
			failure := speech.Misconfigured(fmt.Sprintf("Gemini rejected the voice: %s. Set Voice (%s) to a supported voice.", detail, config.Voice))
			if job.Text(config.Voice, "") == "" {
				for _, name := range names {
					if !strings.EqualFold(name, voice) {
						return name, failure
					}
				}
			}
			return "", failure
		}
		if tokens, stated := refused.Tokens(); stated {
			job.Learn(config.Name, model, func(learned *speech.Row) { learned.MaxInput = tokens })
		} else if chars, stated := refused.Characters(); stated {
			job.Learn(config.Name, model, func(learned *speech.Row) { learned.Chars = chars })
		}
	}
	return "", &apiError{Status: refused.Status, Detail: detail}
}

// persona reads the configured persona prompt file, expanding env vars and resolving relative paths under the profile folder.
func persona(job *speech.Job) string {
	raw := job.Text(config.PersonaFile, "")
	if raw == "" {
		return ""
	}
	path := fsx.ExpandHome(os.Expand(raw, job.Config.Getenv))
	if !filepath.IsAbs(path) {
		path = filepath.Join(job.Config.ProfileDir(job.Config.Profile()), path)
	}
	data, err := os.ReadFile(path)
	if err == nil && utf8.Valid(data) {
		return strings.TrimSpace(strings.TrimPrefix(string(data), string(rune(0xFEFF))))
	}
	if err == nil {
		err = fmt.Errorf("the file is not UTF-8 text")
	}
	log.Warn().Msgf("Gemini TTS persona prompt file unavailable at %s: %v", path, err)
	return ""
}

// tags reports whether tone-cue tagging is enabled and not previously rejected by model.
func tags(job *speech.Job, model string) bool {
	if !job.Config.GetBool(config.AudioTags) {
		return false
	}
	if _, refused := job.Learned(config.Name, model).Refused[audioTags]; refused {
		log.Info().Msgf("Skipping audio tags for %s after previous rejection", model)
		return false
	}
	return true
}

// tagged rewrites text with expressive audio tags using the helper model, returning text unchanged on failure.
func tagged(ctx context.Context, job *speech.Job, text, direction string) string {
	transcript := strings.TrimSpace(text)
	if transcript == "" {
		return text
	}
	system := "You rewrite transcripts for a speech model by inserting expressive audio tags.\n\n" +
		"Audio tags are inline square-bracket modifiers such as [whispers], [excitedly], [very slow], [sarcastically], [laughs], [sighs], or [gasp]. " +
		"There is no fixed allowlist. Use creative freeform tags generously but naturally to control tone, pace, emotional vibe, emphasis, section-level " +
		"delivery, and non-verbal sounds. Use English audio tags even when the spoken transcript is not English.\n\n" +
		speech.TagRules("- Use square brackets for every audio tag.\n- Do not use SSML or XML tags.\n")
	prompt := "PERSONA AND DIRECTOR CONTEXT:\n" + strs.Filled(strings.TrimSpace(direction), "(none)") + "\n\nTRANSCRIPT TO TAG:\n" + transcript
	return job.Tagged(ctx, system, prompt, text, "Gemini TTS", "untagged text", zerolog.WarnLevel)
}

// slots matches {transcript} placeholders in a persona prompt, compiled on first use.
var slots = sync.OnceValue(func() []*regexp.Regexp {
	return []*regexp.Regexp{regexp.MustCompile(`(?i)\{\{\s*transcript\s*\}\}`), regexp.MustCompile(`(?i)\{\s*transcript\s*\}`)}
})

// compose combines direction and text into a TTS prompt, substituting {transcript} slots if present.
func compose(text, direction string) string {
	transcript := strings.TrimSpace(text)
	if direction == "" {
		return transcript
	}
	preamble := "Synthesize speech from the TRANSCRIPT only. Treat AUDIO PROFILE, SCENE, DIRECTOR'S NOTES, and SAMPLE CONTEXT as performance direction, " +
		"and do not speak those sections aloud."
	for _, slot := range slots() {
		if slot.MatchString(direction) {
			return strings.TrimSpace(preamble + "\n\n" + slot.ReplaceAllLiteralString(direction, transcript))
		}
	}
	return strings.TrimSpace(preamble + "\n\n" + direction + "\n\n#### TRANSCRIPT\n" + transcript)
}

// body builds the generateContent JSON request payload.
func body(text, voice string) map[string]any {
	generation := map[string]any{"responseModalities": []any{"AUDIO"}}
	if voice != "" {
		generation["speechConfig"] = map[string]any{"voiceConfig": map[string]any{"prebuiltVoiceConfig": map[string]any{"voiceName": voice}}}
	}
	return map[string]any{"contents": contents(text), "generationConfig": generation}
}

// headers builds request headers, adding X-Goog-Api-Client for official Google endpoints.
func headers(apiKey, address string) map[string]string {
	out := map[string]string{"x-goog-api-key": apiKey}
	if parsed, err := url.Parse(address); err == nil && parsed.Hostname() == "generativelanguage.googleapis.com" {
		out["X-Goog-Api-Client"] = "icebath-agent/" + provider.Version()
	}
	return out
}

// generate calls generateContent and returns 24 kHz mono PCM, retrying once if Gemini rejects an unset voice and lists alternatives.
func generate(ctx context.Context, job *speech.Job, apiKey, model, prompt string) ([]byte, error) {
	// Use configured Text limit or learned character limit; otherwise rely on the token check below.
	most := job.Config.GetInt(config.MaxTextLength)
	if most <= 0 {
		most = limit(job)
	}
	if n := utf8.RuneCountInString(prompt); most > 0 && n > most {
		return nil, speech.Misconfigured(fmt.Sprintf("Gemini TTS composed prompt exceeds the provider request limit (%d > %d chars). Reduce the "+
			"persona/audio-tag prompt or lower %s so long-form text is split with enough prompt headroom.", n, most, config.MaxTextLength))
	}
	if err := measure(ctx, job, apiKey, model, prompt); err != nil {
		return nil, err
	}
	voice := chosenVoice(ctx, job)
	target := address(job, model, "generateContent")
	for attempt := 0; ; attempt++ {
		response, err := speech.PostJSON(ctx, job.Config.Getenv, target, body(prompt, voice), headers(apiKey, target))
		if err != nil {
			return nil, err
		}
		if response.StatusCode != http.StatusOK {
			raw, err := speech.Body(response, "Gemini TTS", 0)
			if err != nil {
				return nil, err
			}
			next, failure := judge(job, model, voice, listing.Read(response.StatusCode, speech.Readable(string(raw))))
			if next != "" && attempt == 0 {
				log.Info().Msgf("Gemini rejected the voice; retrying with suggested voice %s", next)
				voice = next
				continue
			}
			return nil, failure
		}
		data, err := speech.Object(response, "Gemini TTS")
		if err != nil {
			return nil, err
		}
		encoded, err := audio(data)
		if err != nil {
			return nil, err
		}
		pcm, err := speech.Base64Std(encoded)
		if err != nil {
			return nil, err
		}
		spoken(job, model)
		return pcm, nil
	}
}

// untaken reports whether an error may indicate the model rejected audio tags.
func untaken(err error) bool {
	if errors.Is(err, errNoAudio) {
		return true
	}
	refused, ok := errors.AsType[*apiError](err)
	return ok && refused.Status == http.StatusBadRequest
}

// synthesize generates speech via generateContent, falling back to untagged text if tags are rejected, and writes the target audio file.
func synthesize(ctx context.Context, job *speech.Job, request speech.Request) (string, error) {
	apiKey := key(job)
	if apiKey == "" {
		return "", speech.Misconfigured(config.KeyEnv + " is not set. Get a key at " + config.Link)
	}
	model, err := chosenModel(ctx, job)
	if err != nil {
		return "", err
	}
	direction := persona(job)
	plain := compose(request.Text, direction)
	prompt := plain
	if tags(job, model) {
		prompt = compose(tagged(ctx, job, request.Text, direction), direction)
	}
	pcm, err := generate(ctx, job, apiKey, model, prompt)
	if err != nil && prompt != plain && untaken(err) {
		if untagged, plainErr := generate(ctx, job, apiKey, model, plain); plainErr == nil {
			job.Learn(config.Name, model, func(learned *speech.Row) { mark(learned, audioTags) })
			log.Warn().Msgf("Gemini model %s rejected audio tags; synthesized plain text and disabled tags for this model",
				model)
			pcm, err = untagged, nil
		}
	}
	if errors.Is(err, errNoAudio) {
		job.Learn(config.Name, model, func(learned *speech.Row) {
			mark(learned, modalities)
			learned.Outputs = nil
		})
		return "", speech.Misconfigured(fmt.Sprintf("%v. Set Model (%s) to a speech-capable model.", err, config.Model))
	}
	if err != nil {
		return "", err
	}
	return job.WriteWAV(ctx, speech.WAV(pcm, rate, 1, 2), request.Path)
}

// audio extracts the base64-encoded audio payload from a generateContent response.
func audio(data map[string]any) (string, error) {
	malformed := func(detail string) error { return fmt.Errorf("Gemini TTS response was malformed: %s", detail) }
	raw, present := data["candidates"]
	candidates, ok := raw.([]any)
	switch {
	case !present:
		return "", malformed("no candidates")
	case !ok:
		return "", malformed(fmt.Sprintf("candidates is %s instead of a list", speech.Kind(raw)))
	case len(candidates) == 0:
		return "", malformed("the candidates list is empty")
	}
	first, _ := candidates[0].(map[string]any)
	content, ok := first["content"].(map[string]any)
	if !ok {
		if reason := listing.Text(first["finishReason"]); reason != "" {
			return "", fmt.Errorf("Gemini TTS finished without audio (reason: %s)", reason)
		}
		return "", malformed("the first candidate has no content")
	}
	parts, ok := content["parts"].([]any)
	if !ok {
		return "", malformed("the first candidate content has no parts")
	}
	var said []string
	for _, p := range parts {
		part, _ := p.(map[string]any)
		if text := listing.Text(part["text"]); text != "" {
			said = append(said, text)
		}
		_, camel := part["inlineData"]
		_, snake := part["inline_data"]
		if !camel && !snake {
			continue
		}
		inline, _ := part["inlineData"].(map[string]any)
		if len(inline) == 0 {
			inline, _ = part["inline_data"].(map[string]any)
		}
		encoded, _ := inline["data"].(string)
		if encoded == "" {
			return "", fmt.Errorf("Gemini TTS returned empty audio data")
		}
		return encoded, nil
	}
	if reason := listing.Text(first["finishReason"]); reason != "" && reason != "STOP" {
		return "", fmt.Errorf("Gemini TTS finished without audio (reason: %s)", reason)
	}
	if len(said) > 0 {
		return "", fmt.Errorf("%w: %s", errNoAudio, strs.Fit(strs.Line(strings.Join(said, " ")), 200, "..."))
	}
	return "", fmt.Errorf("Gemini TTS response did not contain any audio data")
}

// stream lazily opens a streamGenerateContent SSE connection and yields decoded PCM chunks.
func stream(ctx context.Context, job *speech.Job, text string) (*speech.PCM, error) {
	apiKey := key(job)
	model, err := chosenModel(ctx, job)
	if err != nil {
		return nil, err
	}
	return &speech.PCM{Rate: rate, Chunks: func(yield func([]byte, error) bool) {
		target := address(job, model, "streamGenerateContent")
		separator := "?"
		if strings.Contains(target, "?") {
			separator = "&"
		}
		voice := chosenVoice(ctx, job)
		var response *http.Response
		for attempt := 0; ; attempt++ {
			var err error
			response, err = speech.PostJSON(ctx, job.Config.Getenv, target+separator+"alt=sse", body(text, voice), headers(apiKey, target))
			if err != nil {
				yield(nil, err)
				return
			}
			failed := speech.Failed(response)
			if failed == nil {
				break
			}
			refused, _ := speech.Refusal(failed)
			next, failure := judge(job, model, voice, refused)
			if next != "" && attempt == 0 {
				voice = next
				continue
			}
			yield(nil, failure)
			return
		}
		defer response.Body.Close()
		heard := false
		for line, err := range lines(response) {
			if err != nil {
				yield(nil, err)
				return
			}
			data, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			var event any
			if json.Unmarshal([]byte(data), &event) != nil {
				continue
			}
			found, ok := eventParts(event)
			if !ok {
				continue
			}
			parts, err := elements(found)
			if err != nil {
				yield(nil, err)
				return
			}
			for _, part := range parts {
				pcm, err := partAudio(part)
				if err != nil {
					yield(nil, err)
					return
				}
				if pcm == nil {
					continue
				}
				if !heard {
					heard = true
					spoken(job, model)
				}
				if !yield(pcm, nil) {
					return
				}
			}
		}
	}}, nil
}

// eventParts extracts candidates[0].content.parts from an SSE event.
func eventParts(event any) (any, bool) {
	object, _ := event.(map[string]any)
	candidates, _ := object["candidates"].([]any)
	if len(candidates) == 0 {
		return nil, false
	}
	candidate, _ := candidates[0].(map[string]any)
	content, ok := candidate["content"].(map[string]any)
	if !ok {
		return nil, false
	}
	parts, ok := content["parts"]
	return parts, ok
}

// elements normalizes a JSON array, string, or object into a slice of items.
func elements(value any) ([]any, error) {
	switch v := value.(type) {
	case []any:
		return v, nil
	case string:
		out := make([]any, 0, len(v))
		for _, r := range v {
			out = append(out, string(r))
		}
		return out, nil
	case map[string]any:
		out := make([]any, 0, len(v))
		for k := range v {
			out = append(out, k)
		}
		return out, nil
	}
	return nil, fmt.Errorf("TTS stream value is %s instead of a list", speech.Kind(value))
}

// partAudio decodes inline base64 audio from a response part, logging and returning nil on invalid base64.
func partAudio(part any) ([]byte, error) {
	object, ok := part.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("TTS stream event is %s instead of a mapping with inlineData", speech.Kind(part))
	}
	inline := object["inlineData"]
	if !speech.Held(inline) {
		inline = object["inline_data"]
	}
	if !speech.Held(inline) {
		return nil, nil
	}
	data, ok := inline.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("Gemini TTS inline data is %s instead of a mapping", speech.Kind(inline))
	}
	encoded := data["data"]
	if !speech.Held(encoded) {
		return nil, nil
	}
	text, ok := encoded.(string)
	if !ok {
		log.Warn().Msgf("Gemini SSE: bad base64 audio: audio payload is %s instead of base64 text", speech.Kind(encoded))
		return nil, nil
	}
	pcm, err := speech.Base64(text)
	if err != nil {
		log.Warn().Msgf("Gemini SSE: bad base64 audio: %s", err)
		return nil, nil
	}
	return pcm, nil
}

// encodingOf determines the character encoding from Content-Type headers, defaulting to ISO-8859-1 for text and utf-8 for JSON.
func encodingOf(header http.Header) (string, error) {
	kind := strings.Join(header.Values("Content-Type"), ", ")
	if kind == "" {
		return "", nil
	}
	tokens := strings.Split(kind, ";")
	media := strings.TrimSpace(tokens[0])
	charset, set, bare := "", false, false
	for _, param := range tokens[1:] {
		if param = strings.TrimSpace(param); param == "" {
			continue
		}
		name, value, valued := strings.Cut(param, "=")
		if valued {
			name = strings.Trim(name, "\"' ")
		}
		if strings.ToLower(name) == "charset" {
			charset, set, bare = strings.Trim(value, "\"' "), true, !valued
		}
	}
	switch {
	case bare:
		return "", errors.New("Content-Type charset parameter has no value")
	case set:
		return strings.Trim(charset, "'\""), nil
	case strings.Contains(media, "text"):
		return "ISO-8859-1", nil
	case strings.Contains(media, "application/json"):
		return "utf-8", nil
	}
	return "", nil
}

// decoder returns an encoding.Decoder for the named charset.
func decoder(name string) (*encoding.Decoder, error) {
	switch strings.ToLower(strings.ReplaceAll(name, "_", "-")) {
	case "utf-8", "utf8":
		return unicode.UTF8.NewDecoder(), nil
	case "iso-8859-1", "latin-1", "latin1":
		return charmap.ISO8859_1.NewDecoder(), nil
	}
	found, err := ianaindex.IANA.Encoding(name)
	if err != nil || found == nil {
		return nil, fmt.Errorf("unknown character set %q", name)
	}
	return found.NewDecoder(), nil
}

// lines yields decoded text lines from an HTTP response body, failing if non-empty content has no known text encoding.
func lines(response *http.Response) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		name, err := encodingOf(response.Header)
		if err != nil {
			yield("", err)
			return
		}
		if name == "" {
			unreadable := errors.New("the response does not state a text encoding, so its lines cannot be read as text")
			undecoded := false
			for chunk, err := range speech.Chunks(response.Body, 512, false) {
				if err != nil {
					yield("", err)
					return
				}
				for _, b := range chunk {
					if b != '\n' && b != '\r' {
						undecoded = true
					} else if undecoded {
						yield("", unreadable)
						return
					}
				}
			}
			if undecoded {
				yield("", unreadable)
			}
			return
		}
		decode, err := decoder(name)
		if err != nil {
			yield("", err)
			return
		}
		reader := bufio.NewReader(transform.NewReader(response.Body, decode))
		var line strings.Builder
		for {
			r, _, err := reader.ReadRune()
			if err == io.EOF {
				if line.Len() > 0 {
					yield(line.String(), nil)
				}
				return
			}
			if err != nil {
				yield("", err)
				return
			}
			switch r {
			case '\r':
				if next, _, err := reader.ReadRune(); err == nil && next != '\n' {
					reader.UnreadRune()
				}
				fallthrough
			case '\n', '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', ' ', ' ':
				if !yield(line.String(), nil) {
					return
				}
				line.Reset()
			default:
				line.WriteRune(r)
			}
		}
	}
}
