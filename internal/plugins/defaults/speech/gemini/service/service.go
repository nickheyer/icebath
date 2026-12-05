// Google Gemini's voices, directed by a persona and by audio tags a helper model adds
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
	"unicode/utf8"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/ianaindex"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/gemini/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// PCM Gemini speaks in
const rate = 24000

// These are the keys for model facts from Gemini's listing and from what its replies taught.
const (
	// modalities marks, among a model's refused request fields, a model that refused a request for speech or answered it with text.
	modalities = "responseModalities"
	// audioTags marks, among a model's refused request fields, a model that failed with audio tags in the text and succeeded without
	// them.
	audioTags = "audio_tags"
	// methods is the listing field with the methods a model supports.
	methods = "supportedGenerationMethods"
	// ratio is the extra fact with a model's characters per token, measured with Gemini's token counter.
	ratio = "chars_per_token"
)

// label is the service name that unexpected listing replies are logged under.
const label = "Gemini"

// errNoAudio is the error for a reply with text and no audio.
var errNoAudio = errors.New("Gemini answered text and did not return any audio")

// apiError is a speech request's refusal that did not teach anything about the model or the voice.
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
		Setup:      speech.Setup{Keys: []string{config.KeyEnv, config.GoogleKeyEnv}, SignIn: config.Name, Link: config.Link, Badge: "preview"},
		Choices: []speech.Choices{
			speech.Offered(config.Voice, func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
				return job.Rows(ctx, voices(job), false)
			}, nil),
			speech.Offered(config.Model, offered, nil)},
	}}})
}

// key returns the Gemini key, otherwise the Google key.
func key(job *speech.Job) string {
	return strs.Filled(job.Key(config.KeyEnv, config.Name), job.Key(config.GoogleKeyEnv, config.Name))
}

// base returns the Address setting as a native Gemini base.
func base(job *speech.Job) string {
	return provider.GeminiBase(job.Text(config.BaseURL, ""))
}

// address returns the URL for the model's method. The model is its listed resource name, or an id typed without the models/ prefix.
func address(job *speech.Job, model, method string) string {
	resource := model
	if !strings.Contains(model, "/") {
		resource = "models/" + model
	}
	return base(job) + "/" + resource + ":" + method
}

// models is the list of every model Gemini lists for the key, read page by page, each with its input and output token limits and its
// supported methods. The listing does not state which models speak, so their replies teach it.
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

// voices is the list of voices that Gemini accepts. Gemini does not publish this list, so it contains the voices its refusals listed.
func voices(job *speech.Job) speech.List {
	return speech.List{Service: config.Name, Name: speech.KindVoice, Source: []string{base(job), key(job)}}
}

// spoke reports whether the model returned speech on this profile.
func spoke(job *speech.Job, model string) bool {
	return slices.Contains(job.Learned(config.Name, model).Outputs, "audio")
}

// spoken records that the model returned speech.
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

// mark records that the model refused a request field.
func mark(learned *speech.Row, field string) {
	if learned.Refused == nil {
		learned.Refused = map[string]string{}
	}
	learned.Refused[field] = ""
}

// offered returns the models a user may pick for speech: every listed model that supports generateContent and has not refused a request
// for speech, those that returned speech on this profile first, each in Gemini's order.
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

// chosenModel returns the Model setting, otherwise the first listed model that returned speech on this profile.
func chosenModel(ctx context.Context, job *speech.Job) (string, error) {
	return job.Choose(ctx, config.Model, models(job), func(row speech.Row) bool { return spoke(job, row.ID) }, "Gemini speech model")
}

// chosenVoice returns the Voice setting, otherwise the first voice that Gemini's refusals listed, otherwise empty, which leaves the voice
// to Gemini.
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

// limit returns the characters one request takes with the configured model: what a refusal taught, otherwise the model's input token limit
// at its measured characters per token. 0 when neither is known.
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

// contents returns the contents of a request with the text as its one part.
func contents(text string) []any {
	return []any{map[string]any{"parts": []any{map[string]any{"text": text}}}}
}

// countTokens returns the prompt's token count for the model, from Gemini's token counter.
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

// measure checks the prompt against the model's listed input token limit. The model's characters per token are measured with
// Gemini's token counter when the model supports it, kept for the model, and measured again for a prompt that comes near the limit.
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
			log.Debug().Err(err).Msgf("A Gemini prompt's tokens could not be counted for %s", model)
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

// listedAfter finds where a refusal's message starts to list the values Gemini accepts.
var listedAfter = regexp.MustCompile(`(?i)\b(?:allowed|supported|available|valid|accepted|one of)\b[^:.]{0,40}:\s*(.+)$`)

// namesIn returns the accepted values that a refusal lists. It is empty when the refusal does not list any.
func namesIn(refused listing.Refusal) []string {
	if len(refused.Accepted) > 0 {
		return refused.Accepted
	}
	m := listedAfter.FindStringSubmatch(refused.Message)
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

// judge reads Gemini's refusal for a speech request sent with the model and the voice, and records what it teaches: a model that does not
// return speech, the voices Gemini accepts, the model's input limit. It returns the error to report and, when the Voice setting is empty
// and the refusal lists the accepted voices, the voice to send the request again with.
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
			return "", speech.Misconfigured(fmt.Sprintf("Gemini model %s did not return speech: %s. Set Model (%s) to a speech model.", model, detail,
				config.Model))
		case strings.Contains(lower, "voice"):
			names := namesIn(refused)
			job.Taught(voices(job), speech.KindVoice, names)
			failure := speech.Misconfigured(fmt.Sprintf("Gemini refused the voice: %s. Set Voice (%s) to a voice Gemini accepts.", detail, config.Voice))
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

// persona returns the persona file's text. The path expands the profile's variables, and a relative path is under the profile's folder.
// It is empty, with a warning, when the file can't be read.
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

// tags reports whether audio tags are asked for and the model has not shown that it does not accept them.
func tags(job *speech.Job, model string) bool {
	if !job.Config.GetBool(config.AudioTags) {
		return false
	}
	if _, refused := job.Learned(config.Name, model).Refused[audioTags]; refused {
		log.Info().Msgf("Gemini audio tags were skipped for %s because the model did not accept them before", model)
		return false
	}
	return true
}

// Text with audio tags the speech tags model inserted, unchanged when it fails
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

// Where the persona file marks the transcript
var slots = []*regexp.Regexp{regexp.MustCompile(`(?i)\{\{\s*transcript\s*\}\}`), regexp.MustCompile(`(?i)\{\s*transcript\s*\}`)}

// compose returns the prompt from the persona's direction and the transcript. The transcript fills the persona's transcript slot when the
// persona has a slot.
func compose(text, direction string) string {
	transcript := strings.TrimSpace(text)
	if direction == "" {
		return transcript
	}
	preamble := "Synthesize speech from the TRANSCRIPT only. Treat AUDIO PROFILE, SCENE, DIRECTOR'S NOTES, and SAMPLE CONTEXT as performance direction, " +
		"and do not speak those sections aloud."
	for _, slot := range slots {
		if slot.MatchString(direction) {
			return strings.TrimSpace(preamble + "\n\n" + slot.ReplaceAllLiteralString(direction, transcript))
		}
	}
	return strings.TrimSpace(preamble + "\n\n" + direction + "\n\n#### TRANSCRIPT\n" + transcript)
}

// body returns the speech request body for the text and the voice. Without a voice, Gemini chooses the voice.
func body(text, voice string) map[string]any {
	generation := map[string]any{"responseModalities": []any{"AUDIO"}}
	if voice != "" {
		generation["speechConfig"] = map[string]any{"voiceConfig": map[string]any{"prebuiltVoiceConfig": map[string]any{"voiceName": voice}}}
	}
	return map[string]any{"contents": contents(text), "generationConfig": generation}
}

// headers returns a request's headers: the key, and the client header for Google's own API.
func headers(apiKey, address string) map[string]string {
	out := map[string]string{"x-goog-api-key": apiKey}
	if parsed, err := url.Parse(address); err == nil && parsed.Hostname() == "generativelanguage.googleapis.com" {
		out["X-Goog-Api-Client"] = "icebath-agent/" + provider.Version()
	}
	return out
}

// generate sends one speech request for the prompt to the model and returns its 24 kHz mono PCM. A voice that Gemini refuses while the
// Voice setting is empty is replaced by the refusal's first listed voice, and the request is sent once more.
func generate(ctx context.Context, job *speech.Job, apiKey, model, prompt string) ([]byte, error) {
	// The cap is the Text limit setting, otherwise the model's known cap. An unknown cap is left to the token check below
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
				log.Info().Msgf("Gemini refused the voice and listed the accepted voices, so the speech request is sent again with %s", next)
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

// untaken reports whether a failure with audio tags in the text may mean that the model does not accept them: a reply without audio, or
// a plain 400 refusal.
func untaken(err error) bool {
	if errors.Is(err, errNoAudio) {
		return true
	}
	refused, ok := errors.AsType[*apiError](err)
	return ok && refused.Status == http.StatusBadRequest
}

// synthesize speaks through generateContent: base64 24 kHz mono PCM wrapped as WAV, then converted to the path's container. When speech
// with audio tags fails and the same text without tags succeeds, the model is recorded as not accepting tags. A model that answers with
// text is recorded as not speaking.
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
			log.Warn().Msgf("Gemini model %s did not accept audio tags, so the untagged text was spoken, and the tag rewrite is skipped for this model",
				model)
			pcm, err = untagged, nil
		}
	}
	if errors.Is(err, errNoAudio) {
		job.Learn(config.Name, model, func(learned *speech.Row) {
			mark(learned, modalities)
			learned.Outputs = nil
		})
		return "", speech.Misconfigured(fmt.Sprintf("%v. Set Model (%s) to a speech model.", err, config.Model))
	}
	if err != nil {
		return "", err
	}
	return job.WriteWAV(ctx, speech.WAV(pcm, rate, 1, 2), request.Path)
}

// audio returns the base64 audio in the first candidate's first inline part. A reply with text parts and no audio fails with errNoAudio,
// and any other reply without audio fails with a description of the missing part.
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
			return "", fmt.Errorf("Gemini TTS stopped without audio, with the finish reason %s", reason)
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
		return "", fmt.Errorf("Gemini TTS stopped without audio, with the finish reason %s", reason)
	}
	if len(said) > 0 {
		return "", fmt.Errorf("%w: %s", errNoAudio, strs.Fit(strs.Line(strings.Join(said, " ")), 200, "..."))
	}
	return "", fmt.Errorf("Gemini TTS response did not contain any audio data")
}

// stream returns a sentence's PCM from streamGenerateContent's server-sent events, decoding each inline part on arrival. The request is
// sent when the audio is first read. A voice that Gemini refuses while the Voice setting is empty is replaced by the refusal's first
// listed voice.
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

// eventParts returns an event's candidates[0].content.parts value, and false when the event does not have that value.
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

// What walking over a JSON value gives: a list's items, a text's characters, an object's keys. Refused for any other value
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

// partAudio returns the PCM in a part's inline audio. It is nil when the part has no audio, or when the audio is not base64, which is
// logged as a warning.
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

// encodingOf returns the body's text encoding from a reply's Content-Type: its charset, otherwise Latin-1 for text and UTF-8 for JSON.
// It is empty when the Content-Type does not imply an encoding.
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

// decoder returns the decoder for a named text encoding, which turns unreadable bytes into U+FFFD.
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

// lines returns a streamed reply's lines, decoded in the encoding from its headers and split at every text line boundary. A reply without an
// encoding fails when it has a line, because the line can't be read as text.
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
