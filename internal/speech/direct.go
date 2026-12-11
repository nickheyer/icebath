package speech

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"time"

	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

// hallucinations are phrases speech recognizers commonly produce from silent or near-silent audio, matched in lowercase with trailing
// periods and exclamation marks removed.
var hallucinations = []string{
	"thank you", "thanks for watching", "subscribe to my channel", "like and subscribe", "please subscribe", "thank you for watching", "bye",
	"you", "the end", "продолжение следует", "sous-titres", "sous-titres réalisés par la communauté d'amara.org",
	"sottotitoli creati dalla comunità amara.org", "untertitel von stephanie geiges", "amara.org", "www.mooji.org", "ご視聴ありがとうございました",
}

// repeatFiller is the source of the expression matching repetitive filler such as "Thank you. Thank you. Thank you.", written so the
// same text compiles in Go and in a JavaScript client.
const repeatFiller = `^(?:thank you|thanks|bye|you|ok|okay|the end|[.,!\s])+$`

// repeated matches repetitive filler, ignoring case.
var repeated = regexp.MustCompile(`(?i)` + repeatFiller)

// Hallucinated reports whether transcript is empty or a known silence hallucination.
func Hallucinated(transcript string) bool {
	cleaned := strings.ToLower(strings.TrimSpace(transcript))
	return cleaned == "" || slices.Contains(hallucinations, strings.TrimRight(cleaned, ".!")) || repeated.MatchString(cleaned)
}

// Filter is the silence hallucination contract the relay path applies, shipped to clients so a direct transcription agrees with a relayed
// one instead of sending "thank you" heard on silence as a real message.
type Filter struct {
	Phrases []string
	// Repeat is a case-insensitive regular expression matching repetitive filler.
	Repeat string
}

// HallucinationFilter returns the silence hallucination filter in a form clients can apply.
func HallucinationFilter() Filter {
	return Filter{Phrases: slices.Sorted(slices.Values(hallucinations)), Repeat: repeatFiller}
}

// Route tells a client how to reach one speech direction: directly with the profile's own credentials, or relayed through this server.
type Route struct {
	// Direct is true when the client may call the service itself; false relays through this server.
	Direct bool
	// Reason says why the direction relays.
	Reason string
	// Wire names the request shape the client speaks to the service; each speech plugin names its own.
	Wire     string
	Provider string
	BaseURL  string
	// Key is the credential, which the client keeps in memory only.
	Key   string
	Model string
	// Language is the spoken language code for speech to text, or empty to detect it.
	Language string
	// Timeout is the speech-to-text request deadline.
	Timeout time.Duration
	// Voice and Speed configure text to speech; empty and 0 use the service defaults.
	Voice string
	Speed float64
	// Extra holds additional fields sent in each request: body fields for text to speech, form fields for speech to text.
	Extra map[string]string
	// MinLen is the minimum characters per streamed sentence chunk for text to speech.
	MinLen int
	// Filter is the silence hallucination filter for speech-to-text transcripts.
	Filter *Filter
	// Streaming is true when live dictation through this server is available.
	Streaming bool
}

// Relay returns a route that relays through this server and says why, without any credential.
func Relay(reason string) Route {
	return Route{Reason: reason}
}

// Directions holds the client routes for speech to text and text to speech.
type Directions struct {
	Recognition, Speaking Route
}

// Caller describes the client asking how to reach speech services.
type Caller struct {
	// Relay is the client's own verdict that it can only relay audio, such as a web page.
	Relay bool
	// Here is the server's verdict that the client runs on this computer.
	Here bool
}

// withheld returns why the profile keeps its API keys from caller, or empty when caller may call online services directly. Keys leave
// the server only when the person chose so in voice.client_direct, and only for the apps that choice covers.
func (j *Job) withheld(caller Caller) string {
	if caller.Relay {
		return "The app relays audio through icebath."
	}
	switch Chosen(j.Config, speechconfig.ClientDirect) {
	case speechconfig.DirectAnywhere:
		return ""
	case speechconfig.DirectHere:
		if caller.Here {
			return ""
		}
		return "Direct speech is allowed only for apps on the computer running icebath."
	}
	return "Direct speech is turned off."
}

// DirectFor reports whether the profile lets a client call online speech services itself with the profile's API keys. here is true for a
// client on this computer.
func (j *Job) DirectFor(here bool) bool {
	return j.withheld(Caller{Here: here}) == ""
}

// Directions resolves how caller reaches speech to text and text to speech for the profile. A caller the profile keeps its keys from relays
// both directions and no credential is resolved. Services that only run on this server, and any resolution failure, relay. Live dictation
// always goes through this server, whichever route the files take.
func (j *Job) Directions(ctx context.Context, caller Caller) Directions {
	var out Directions
	if reason := j.withheld(caller); reason != "" {
		out = Directions{Recognition: Relay(reason), Speaking: Relay(reason)}
	} else {
		out = Directions{Recognition: j.directRecognition(ctx), Speaking: j.directSpeaking(ctx)}
	}
	out.Recognition.Streaming = j.Streaming(ctx)
	return out
}

// Streaming reports whether live dictation can open for the profile: streaming is on and the ready recognizer is an online service with a
// live session.
func (j *Job) Streaming(ctx context.Context) bool {
	r := j.Recognition(ctx)
	return r.Hindrance == nil && j.Config.GetBool(speechconfig.Streaming) && !r.Recognizer.Local && r.Recognizer.Live != nil
}

// directRecognition resolves the speech-to-text route through the active recognizer's own resolver.
func (j *Job) directRecognition(ctx context.Context) Route {
	if !j.Config.GetBool(speechconfig.STTEnabled) {
		return Relay("Speech to text is off.")
	}
	r := j.Recognition(ctx)
	recognizer := r.Recognizer
	switch {
	case r.Hindrance != nil:
		return Relay(r.Hindrance.Sentence())
	case recognizer.Program:
		return Relay(recognizer.Name + " is a program on the server.")
	case recognizer.Local:
		return Relay(recognizer.Title + " runs on the server.")
	case recognizer.Direct == nil:
		return Relay(recognizer.Title + " has no direct route for clients.")
	}
	route := recognizer.Direct(ctx, j)
	if !route.Direct {
		return route
	}
	filter := HallucinationFilter()
	route.Provider, route.Filter = recognizer.Name, &filter
	if route.Language == "" {
		route.Language = j.language(recognizer)
	}
	return route
}

// directSpeaking resolves the text-to-speech route through the configured voice's own resolver.
func (j *Job) directSpeaking(ctx context.Context) Route {
	voice, name := j.speaker()
	switch {
	case voice.Name != name:
		return Relay("No voice is named " + name + ".")
	case voice.Program:
		return Relay(voice.Name + " is a program on the server.")
	case voice.Local:
		return Relay(voice.Title + " runs on the server.")
	case voice.Direct == nil:
		return Relay(voice.Title + " has no direct route for clients.")
	}
	route := voice.Direct(ctx, j)
	if !route.Direct {
		return route
	}
	route.Provider, route.MinLen = voice.Name, max(1, j.Config.GetInt(speechconfig.StreamingMinLen))
	return route
}
