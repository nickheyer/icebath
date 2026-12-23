package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/speech/listing"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// RPC timeouts for starting, polling, and canceling a voice stream, listing voices, and warming or releasing a model.
const (
	speechStart  = 30 * time.Second
	speechPoll   = 15 * time.Second
	speechCancel = 5 * time.Second
	voiceFind    = 20 * time.Second
	voiceWarm    = 2 * time.Minute
)

// Stream buffer and timeout limits for initial and subsequent audio chunks.
const (
	streamHeld  = 1 << 20
	streamFirst = 30 * time.Second
	streamStall = 10 * time.Second
)

// streamRank places extension voice streams after built-in providers in tts.streaming.provider auto ordering.
const streamRank = 100

// listingKept is the cache lifetime for a voice listing page.
const listingKept = 5 * time.Minute

// voicePages caches extension voice pages per profile, falling back to cached results when the extension is unreachable.
var voicePages = &listing.Store[speech.Page]{File: "extension_voices.json"}

// Setting keys for voice and recognizer selections under an extension's section.
const (
	pickedVoice    = "voice"
	pickedModel    = "model"
	pickedLanguage = "language"
)

// formatWord matches valid lowercase alphanumeric audio file extensions, compiled on first use.
var formatWord = lazyRegexp(`^[a-z0-9]{1,8}$`)

// voice adapts an extension Voice registration for the speech host.
type voice struct {
	s     services
	guest *extensions.Guest
	key   string
	spec  *protocolv1.Voice
	// name is the tts.provider key, and title is the display name.
	name, title string
}

func (s services) Voices(cfg *config.Config) []speech.Voice {
	var out []speech.Voice
	for _, guest := range s.running(cfg) {
		for _, item := range extensions.Specs[protocolv1.Voice](guest) {
			name := serviceName(item.Spec.GetName(), item.Key)
			v := voice{s: s, guest: guest, key: item.Key, spec: item.Spec, name: name, title: cmp.Or(strings.TrimSpace(item.Spec.GetTitle()), name)}
			out = append(out, v.offered())
		}
	}
	return out
}

// offered converts the voice registration into a speech.Voice.
func (v voice) offered() speech.Voice {
	e, needs := v.guest.Extension(), v.spec.GetNeeds()
	ready := func(job *speech.Job) bool { return job.Config != nil && extensions.Unset(job.Config, needs) == "" }
	opus, format := writes(v.spec.GetFormats())
	out := speech.Voice{Name: v.name, Title: v.title, About: cmp.Or(v.spec.GetAbout(), "Provided by extension "+e.Title()), Label: label(v.title, e),
		Setup: speech.Setup{Keys: needs}, Ready: ready, Synthesize: v.synthesize, Opus: opus, Format: format}
	if limit := int(v.spec.GetLimit()); limit > 0 {
		out.Limit = func(*speech.Job) int { return limit }
	}
	if v.spec.GetLists() {
		out.Catalog = &speech.Catalog{Picks: v.spec.GetPicks(), Title: label(v.title, e), Find: v.find}
		if config.Named(v.name) {
			out.Catalog.Setting = v.setting(pickedVoice)
		}
	}
	if len(v.spec.GetModels()) > 0 && config.Named(v.name) {
		out.Choices = append(out.Choices, speech.Choices{Setting: v.setting(pickedModel), List: v.models})
	}
	if v.spec.GetStreams() {
		out.Stream = &speech.Stream{Rank: streamRank, Label: label(v.title, e) + " streaming", Ready: ready, Open: v.open}
	}
	if v.spec.GetWarms() {
		out.Warm, out.Release, out.Resident = v.warm, v.release, true
	}
	return out
}

// voicesSection returns the settings section key for an extension's voices.
func voicesSection(extension string) string {
	return extensionsconfig.Of(extension, extensionsconfig.Voices)
}

// setting returns a voice setting key under the extension's settings section.
func (v voice) setting(name string) string {
	return voicesSection(v.guest.Extension().Name) + "." + v.name + "." + name
}

// picked returns the requested voice, the configured voice, or "" to use the voice's default.
func (v voice) picked(job *speech.Job, asked string) string {
	if asked = strings.TrimSpace(asked); asked != "" || !v.spec.GetLists() || !config.Named(v.name) || job.Config == nil {
		return asked
	}
	return strings.TrimSpace(job.Config.GetString(v.setting(pickedVoice)))
}

// model returns the configured model or the voice's default model.
func (v voice) model(job *speech.Job) string {
	if len(v.spec.GetModels()) > 0 && config.Named(v.name) && job.Config != nil {
		if model := strings.TrimSpace(job.Config.GetString(v.setting(pickedModel))); model != "" {
			return model
		}
	}
	return v.spec.GetDefaultModel()
}

// models returns the voice's available model choices.
func (v voice) models(context.Context, *speech.Job) ([]speech.Pick, error) {
	return modelPicks(v.spec.GetModels()), nil
}

// modelPicks converts protocol SpeechModel entries into speech.Pick items.
func modelPicks(models []*protocolv1.SpeechModel) []speech.Pick {
	var out []speech.Pick
	for _, model := range models {
		if id := strings.TrimSpace(model.GetId()); id != "" {
			out = append(out, speech.Pick{Value: id, Title: cmp.Or(strings.TrimSpace(model.GetTitle()), id), About: strs.Line(model.GetAbout())})
		}
	}
	return out
}

// writes determines the Ogg Opus compatibility and fixed output format from the voice's supported formats.
func writes(formats []string) (speech.Opus, string) {
	var known []string
	words := formatWord()
	for _, format := range formats {
		if format = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(format), ".")); words.MatchString(format) && !slices.Contains(known, format) {
			known = append(known, format)
		}
	}
	opus := speech.NativeOpus
	if len(known) > 0 && !slices.Contains(known, "ogg") && !slices.Contains(known, "opus") {
		opus = speech.TranscodedOpus
	}
	if len(known) != 1 {
		return opus, ""
	}
	if known[0] == "opus" {
		return opus, "ogg"
	}
	return opus, known[0]
}

// synthesize generates a complete audio file at the requested path, updating the file extension if the response specifies another.
func (v voice) synthesize(ctx context.Context, job *speech.Job, request speech.Request) (string, error) {
	ending := filepath.Ext(request.Path)
	asked := &protocolv1.Speak{Text: request.Text, Format: strings.TrimPrefix(ending, "."), Instructions: request.Instructions,
		Voice: v.picked(job, request.Voice), Model: v.model(job)}
	if speed, set := job.Speed(request, ""); set {
		asked.Speed = speed
	}
	var audio protocolv1.Audio
	if err := v.guest.Call(ctx, voiceKind(), v.key, asked, &audio, 0); err != nil {
		return "", err
	}
	if len(audio.GetAudio()) == 0 {
		return "", fmt.Errorf("voice %s from extension %s returned empty audio", v.title, v.guest.Extension().Title())
	}
	path := request.Path
	format := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(audio.GetFormat()), "."))
	switch {
	case format == "" || "."+format == ending:
	case !formatWord().MatchString(format):
		return "", fmt.Errorf("voice %s from extension %s returned invalid audio format %q",
			v.title, v.guest.Extension().Title(), audio.GetFormat())
	default:
		path = strings.TrimSuffix(path, ending) + "." + format
	}
	if job.Unwritable != nil {
		if reason := job.Unwritable(path); reason != "" {
			return "", errors.New(reason)
		}
	}
	return path, fsx.Write(path, audio.GetAudio(), 0o644)
}

// open starts a streaming synthesis session and returns a PCM reader fed by background polling.
func (v voice) open(ctx context.Context, job *speech.Job, text string) (*speech.PCM, error) {
	start := &protocolv1.SpeechStart{Text: text, Voice: v.picked(job, ""), Model: v.model(job)}
	if speed, set := job.Speed(speech.Request{}, ""); set {
		start.Speed = speed
	}
	began := time.Now()
	var opened protocolv1.SpeechOpened
	if err := v.guest.Call(ctx, voiceKind(), v.key, start, &opened, speechStart); err != nil {
		return nil, err
	}
	title, handle := v.guest.Extension().Title(), opened.GetHandle()
	rate := int(cmp.Or(opened.GetRate(), v.spec.GetRate()))
	switch {
	case handle == "":
		return nil, fmt.Errorf("Voice %s from extension %s started a stream without a session handle.", v.title, title)
	case rate <= 0:
		v.cancel(handle)
		return nil, fmt.Errorf("Voice %s from extension %s streams without a sample rate and cannot be played.", v.title, title)
	}
	pieces := speech.NewPieces(rate, streamHeld, streamFirst, streamStall)
	go v.pump(ctx, handle, pieces, began)
	return pieces.PCM(), nil
}

// pump polls the extension for audio chunks until completion, cancellation, or timeout, and reports stream metrics.
func (v voice) pump(ctx context.Context, handle string, pieces *speech.Pieces, began time.Time) {
	polling, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		select {
		case <-pieces.Done():
			stop()
		case <-polling.Done():
		}
	}()
	var first time.Duration
	after, failed := int64(0), false
	for polling.Err() == nil {
		var got protocolv1.SpeechPieces
		err := v.guest.Ask(polling, voiceKind(), v.key, &protocolv1.SpeechPoll{Handle: handle, After: after}, &got, speechPoll)
		if polling.Err() != nil {
			break
		}
		if err != nil {
			failed = true
			pieces.End(int(after), v.lost(err))
			break
		}
		for _, piece := range got.GetPieces() {
			number := piece.GetNumber()
			if number < after {
				continue
			}
			if !pieces.Put(polling, int(number), piece.GetPcm()) {
				break
			}
			if first == 0 {
				first = time.Since(began)
			}
			if number == after {
				after++
			}
		}
		if !got.GetDone() {
			continue
		}
		var why error
		if failure := strings.TrimSpace(got.GetFailure()); failure != "" {
			failed = true
			why = fmt.Errorf("Voice %s from extension %s failed mid-sentence: %s", v.title, v.guest.Extension().Title(),
				strs.Lower(strs.Full(failure)))
		}
		pieces.End(int(after), why)
		break
	}
	select {
	case <-pieces.Done():
	case <-ctx.Done():
		pieces.Stop()
	}
	stopped, stalled := pieces.Stopped()
	outcome := streamSpoken
	switch {
	case stalled:
		outcome = streamStalled
		log.Warn().Str("extension", v.guest.Extension().Name).Str("voice", v.name).
			Msgf("Voice %s from extension %s stalled mid-sentence, ending with partial audio", v.title, v.guest.Extension().Title())
	case stopped:
		outcome = streamStopped
	case failed:
		outcome = streamFailed
	}
	if stopped {
		v.cancel(handle)
	}
	v.s.told.spoke(outcome, time.Since(began), first)
}

// lost formats the error when a voice stream terminates unexpectedly.
func (v voice) lost(err error) error {
	title := v.guest.Extension().Title()
	switch answered, coded := errors.AsType[*wire.Error](err); {
	case coded && answered.Code == protocolv1.Code_CODE_UNKNOWN:
		return fmt.Errorf("Extension %s restarted while voice %s was speaking, dropping remainder of sentence.", title, v.title)
	case !v.guest.Running():
		return fmt.Errorf("Extension %s stopped while voice %s was speaking, dropping remainder of sentence.", title, v.title)
	}
	return fmt.Errorf("Voice %s from extension %s disconnected mid-sentence: %s", v.title, title, strs.Lower(strs.Full(err.Error())))
}

// cancel aborts an active stream at the extension.
func (v voice) cancel(handle string) {
	v.guest.Ask(context.Background(), voiceKind(), v.key, &protocolv1.SpeechCancel{Handle: handle}, nil, speechCancel)
}

// find returns a cached or freshly fetched voice listing page, invalidating entries written before the profile's extensions changed.
func (v voice) find(ctx context.Context, job *speech.Job, search speech.Search) (speech.Page, error) {
	read := func(ctx context.Context) ([]speech.Page, error) {
		page, err := v.ask(ctx, search)
		if err != nil {
			return nil, err
		}
		return []speech.Page{page}, nil
	}
	if job == nil || job.Config == nil {
		pages, err := read(ctx)
		if err != nil {
			return speech.Page{}, err
		}
		return pages[0], nil
	}
	e := v.guest.Extension()
	var version string
	if e.Manifest != nil {
		version = e.Manifest.Version
	}
	key := listing.Key(v.name, "voices", e.Name, e.Dir, e.Record.Digest, version, v.key, search.Query, search.Language, search.Gender,
		search.Cursor, fmt.Sprint(search.Size))
	_, at, held := voicePages.Kept(job.Config, key)
	refresh := held && at.Before(v.s.listed.changed(v.guest.Profile()))
	pages, err := voicePages.Get(ctx, job.Config, key, listingKept, refresh, read)
	if err != nil {
		return speech.Page{}, err
	}
	if len(pages) == 0 {
		return speech.Page{}, nil
	}
	return pages[0], nil
}

// ask queries the extension for a single voice listing page.
func (v voice) ask(ctx context.Context, search speech.Search) (speech.Page, error) {
	asked := &protocolv1.VoiceFind{Query: search.Query, Language: search.Language, Gender: search.Gender, Cursor: search.Cursor,
		Size: int32(min(max(search.Size, 0), 1000))}
	var found protocolv1.VoiceFound
	if err := v.guest.Call(ctx, voiceKind(), v.key, asked, &found, voiceFind); err != nil {
		return speech.Page{}, err
	}
	page := speech.Page{Next: found.GetNext(), Total: int(found.GetTotal())}
	for _, entry := range found.GetVoices() {
		page.Voices = append(page.Voices, speech.Persona{ID: entry.GetId(), Name: entry.GetName(), Languages: entry.GetLanguages(),
			Gender: entry.GetGender(), Styles: entry.GetStyles(), Rate: int(entry.GetRate()), About: entry.GetAbout(), Preview: entry.GetPreview()})
	}
	return page, nil
}

// warm preloads the voice model when speech is enabled, starting the extension if needed.
func (v voice) warm(ctx context.Context, _ *speech.Job) (speech.Warmth, error) {
	if err := v.guest.Call(ctx, voiceKind(), v.key, &protocolv1.VoiceWarm{}, nil, voiceWarm); err != nil {
		return speech.WarmFailed, err
	}
	return speech.WarmLoaded, nil
}

// release unloads the voice model when speech is disabled while the extension is running.
func (v voice) release(ctx context.Context, _ *speech.Job) error {
	if !v.guest.Running() {
		return nil
	}
	return v.guest.Ask(ctx, voiceKind(), v.key, &protocolv1.VoiceRelease{}, nil, voiceWarm)
}

// listings tracks when each profile's extensions last changed to invalidate stale cached voice pages.
type listings struct {
	mu      sync.Mutex
	changes map[string]time.Time
}

// changed returns when the profile's extensions last changed, or the zero time if unchanged.
func (l *listings) changed(profile string) time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.changes[profile]
}

// drop records the current time as the last extension change for a profile.
func (l *listings) drop(profile string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.changes[profile] = time.Now()
}

// voiceFaults validates fields in an extension voice spec.
func voiceFaults(spec proto.Message) []string {
	v, ok := spec.(*protocolv1.Voice)
	if !ok {
		return nil
	}
	var out []string
	if v.GetStreams() && v.GetRate() <= 0 {
		out = append(out, "Streaming is enabled without a default sample rate, so each stream must provide its own rate to play.")
	}
	words := formatWord()
	for _, format := range v.GetFormats() {
		if !words.MatchString(strings.ToLower(strings.TrimPrefix(strings.TrimSpace(format), "."))) {
			out = append(out, fmt.Sprintf("Invalid audio format %q, ignoring entry.", format))
		}
	}
	if v.GetPicks() && !v.GetLists() {
		out = append(out, "Model voice selection is enabled without listing any voices.")
	}
	if v.GetLimit() < 0 {
		out = append(out, "Negative character limit, using built-in limit instead.")
	}
	var ids []string
	for _, model := range v.GetModels() {
		if id := strings.TrimSpace(model.GetId()); id == "" {
			out = append(out, "A listed model is missing an id and cannot be selected.")
		} else {
			ids = append(ids, id)
		}
	}
	if fallback := v.GetDefaultModel(); fallback != "" && len(ids) > 0 && !slices.Contains(ids, fallback) {
		out = append(out, fmt.Sprintf("Default model %s is not in the listed models.", fallback))
	}
	return out
}
