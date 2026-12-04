package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Longest a voice of an extension may take to begin a stream, to answer one poll of its pieces, to let go of a stream, to find its voices,
// and to load or let go of its model
const (
	speechStart  = 30 * time.Second
	speechPoll   = 15 * time.Second
	speechCancel = 5 * time.Second
	voiceFind    = 20 * time.Second
	voiceWarm    = 2 * time.Minute
)

// Bytes of PCM a stream of a voice of an extension may hold ahead of what is played, the longest its first piece is waited for, and the
// longest each piece after it
const (
	streamHeld  = 1 << 20
	streamFirst = 30 * time.Second
	streamStall = 10 * time.Second
)

// Place of the streams of the voices of extensions among those tts.streaming.provider auto tries, after icebath's own
const streamRank = 100

// How long a page of the voices a voice of an extension lists is kept before the extension is asked again
const listingKept = 5 * time.Minute

// Settings of what a voice or recognizer of an extension uses, each under its own section of the extension's settings
const (
	pickedVoice    = "voice"
	pickedModel    = "model"
	pickedLanguage = "language"
)

// Format of a file a voice may name: lower case letters and digits, as the ending of a file's name
var formatWord = regexp.MustCompile(`^[a-z0-9]{1,8}$`)

// One voice an extension registered
type voice struct {
	s     services
	guest *extensions.Guest
	key   string
	spec  *protocolv1.Voice
	// As tts.provider names it, and as a user knows it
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

// The voice as the speech host offers it: its whole files, its stream where it streams, its catalog of voices where it lists them, its
// models, and its model loaded as speech turns on where it keeps one
func (v voice) offered() speech.Voice {
	e, needs := v.guest.Extension(), v.spec.GetNeeds()
	ready := func(job *speech.Job) bool { return job.Config != nil && extensions.Unset(job.Config, needs) == "" }
	opus, format := writes(v.spec.GetFormats())
	out := speech.Voice{Name: v.name, Title: v.title, About: cmp.Or(v.spec.GetAbout(), "From the extension "+e.Title()), Label: label(v.title, e),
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

// Section of the settings of what the voices of an extension speak with
func voicesSection(extension string) string {
	return extensionsconfig.Of(extension, extensionsconfig.Voices)
}

// One setting of what the voice speaks with, under its section of the extension's settings
func (v voice) setting(name string) string {
	return voicesSection(v.guest.Extension().Name) + "." + v.name + "." + name
}

// Voice a request speaks with: the one the call picked, otherwise the one the user picked on the voice's page, empty for the voice's own
func (v voice) picked(job *speech.Job, asked string) string {
	if asked = strings.TrimSpace(asked); asked != "" || !v.spec.GetLists() || !config.Named(v.name) || job.Config == nil {
		return asked
	}
	return strings.TrimSpace(job.Config.GetString(v.setting(pickedVoice)))
}

// Model a request speaks with: the one the user picked, otherwise the voice's own default
func (v voice) model(job *speech.Job) string {
	if len(v.spec.GetModels()) > 0 && config.Named(v.name) && job.Config != nil {
		if model := strings.TrimSpace(job.Config.GetString(v.setting(pickedModel))); model != "" {
			return model
		}
	}
	return v.spec.GetDefaultModel()
}

// Models of the voice a user picks from on its page
func (v voice) models(context.Context, *speech.Job) ([]speech.Pick, error) {
	return modelPicks(v.spec.GetModels()), nil
}

// Models of a voice or recognizer as a picker lists them
func modelPicks(models []*protocolv1.SpeechModel) []speech.Pick {
	var out []speech.Pick
	for _, model := range models {
		if id := strings.TrimSpace(model.GetId()); id != "" {
			out = append(out, speech.Pick{Value: id, Title: cmp.Or(strings.TrimSpace(model.GetTitle()), id), About: strs.Line(model.GetAbout())})
		}
	}
	return out
}

// How the voice gives the Ogg Opus of a voice bubble, and the one format it writes whatever it is asked, from the formats it says it
// writes: Ogg Opus itself when it writes ogg or opus or any format asked, otherwise made from its files. An opus file is Ogg Opus, so a
// voice that writes opus alone writes ogg
func writes(formats []string) (speech.Opus, string) {
	var known []string
	for _, format := range formats {
		if format = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(format), ".")); formatWord.MatchString(format) && !slices.Contains(known, format) {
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

// Writes the speech of the request's text as one file the voice makes whole, at the path in the format its ending names, or at that path
// ending in the format the voice answered with
func (v voice) synthesize(ctx context.Context, job *speech.Job, request speech.Request) (string, error) {
	ending := filepath.Ext(request.Path)
	asked := &protocolv1.Speak{Text: request.Text, Format: strings.TrimPrefix(ending, "."), Instructions: request.Instructions,
		Voice: v.picked(job, request.Voice), Model: v.model(job)}
	if speed, set := job.Speed(request, ""); set {
		asked.Speed = speed
	}
	var audio protocolv1.Audio
	if err := v.guest.Call(ctx, voiceKind, v.key, asked, &audio, 0); err != nil {
		return "", err
	}
	if len(audio.GetAudio()) == 0 {
		return "", fmt.Errorf("the voice %s of the extension %s made no speech", v.title, v.guest.Extension().Title())
	}
	path := request.Path
	format := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(audio.GetFormat()), "."))
	switch {
	case format == "" || "."+format == ending:
	case !formatWord.MatchString(format):
		return "", fmt.Errorf("the voice %s of the extension %s answered with speech of the format %q, which no file can be named for",
			v.title, v.guest.Extension().Title(), strs.Head(audio.GetFormat(), 32))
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

// Opens the stream of one sentence at the extension and polls it for its pieces behind the reader, who plays them in their order as they
// come
func (v voice) open(ctx context.Context, job *speech.Job, text string) (*speech.PCM, error) {
	start := &protocolv1.SpeechStart{Text: text, Voice: v.picked(job, ""), Model: v.model(job)}
	if speed, set := job.Speed(speech.Request{}, ""); set {
		start.Speed = speed
	}
	began := time.Now()
	var opened protocolv1.SpeechOpened
	if err := v.guest.Call(ctx, voiceKind, v.key, start, &opened, speechStart); err != nil {
		return nil, err
	}
	title, handle := v.guest.Extension().Title(), opened.GetHandle()
	rate := int(cmp.Or(opened.GetRate(), v.spec.GetRate()))
	switch {
	case handle == "":
		return nil, fmt.Errorf("The voice %s of the extension %s began a stream with no handle to ask for its speech by.", v.title, title)
	case rate <= 0:
		v.cancel(handle)
		return nil, fmt.Errorf("The voice %s of the extension %s streams at no rate, so its speech can't be played.", v.title, title)
	}
	pieces := speech.NewPieces(rate, streamHeld, streamFirst, streamStall)
	go v.pump(ctx, handle, pieces, began)
	return pieces.PCM(), nil
}

// Polls the stream for its pieces until the last, handing each over in its order and asking again only once they were taken, so a voice
// faster than the speech is played waits at the extension. The stream is let go of at the extension once the pieces were stopped, as the
// person cuts the speech, a voice stalls or icebath stops listening, and how it ended is told to monitoring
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
		err := v.guest.Ask(polling, voiceKind, v.key, &protocolv1.SpeechPoll{Handle: handle, After: after}, &got, speechPoll)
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
			why = fmt.Errorf("The voice %s of the extension %s failed mid-sentence: %s", v.title, v.guest.Extension().Title(),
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
			Msgf("The voice %s of the extension %s stalled mid-sentence, so the sentence ends with what was said", v.title, v.guest.Extension().Title())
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

// Why a stream of the voice ended before its last piece, in words a user reads
func (v voice) lost(err error) error {
	title := v.guest.Extension().Title()
	switch answered, coded := errors.AsType[*wire.Error](err); {
	case coded && answered.Code == protocolv1.Code_CODE_UNKNOWN:
		return fmt.Errorf("The extension %s started again while its voice %s spoke, so the rest of the sentence was not said.", title, v.title)
	case !v.guest.Running():
		return fmt.Errorf("The extension %s stopped while its voice %s spoke, so the rest of the sentence was not said.", title, v.title)
	}
	return fmt.Errorf("The voice %s of the extension %s stopped mid-sentence: %s", v.title, title, strs.Lower(strs.Full(err.Error())))
}

// Lets go of a stream at the extension while its code runs, so it stops making what nobody plays
func (v voice) cancel(handle string) {
	v.guest.Ask(context.Background(), voiceKind, v.key, &protocolv1.SpeechCancel{Handle: handle}, nil, speechCancel)
}

// One page of the voices the voice lists for a search, kept a while so a picker opened again or a page of find_voices asked again does not
// ask the extension each time
func (v voice) find(ctx context.Context, _ *speech.Job, search speech.Search) (speech.Page, error) {
	key := listingKey{profile: v.guest.Profile(), extension: v.guest.Extension().Name, voice: v.key, search: search}
	if page, ok := v.s.listed.get(key); ok {
		return page, nil
	}
	asked := &protocolv1.VoiceFind{Query: search.Query, Language: search.Language, Gender: search.Gender, Cursor: search.Cursor,
		Size: int32(min(max(search.Size, 0), 1000))}
	var found protocolv1.VoiceFound
	if err := v.guest.Call(ctx, voiceKind, v.key, asked, &found, voiceFind); err != nil {
		return speech.Page{}, err
	}
	page := speech.Page{Next: found.GetNext(), Total: int(found.GetTotal())}
	for _, entry := range found.GetVoices() {
		page.Voices = append(page.Voices, speech.Persona{ID: entry.GetId(), Name: entry.GetName(), Languages: entry.GetLanguages(),
			Gender: entry.GetGender(), Styles: entry.GetStyles(), Rate: int(entry.GetRate()), About: entry.GetAbout(), Preview: entry.GetPreview()})
	}
	v.s.listed.put(key, page)
	return page, nil
}

// Loads what the voice keeps between requests as speech turns on, starting its extension when it does not run
func (v voice) warm(ctx context.Context, _ *speech.Job) error {
	return v.guest.Call(ctx, voiceKind, v.key, &protocolv1.VoiceWarm{}, nil, voiceWarm)
}

// Lets go of what the voice keeps once nothing holds speech, while its extension runs
func (v voice) release(ctx context.Context, _ *speech.Job) error {
	if !v.guest.Running() {
		return nil
	}
	return v.guest.Ask(ctx, voiceKind, v.key, &protocolv1.VoiceRelease{}, nil, voiceWarm)
}

// Pages of the voices the voices of extensions list, by what was asked of which voice of which profile, each with when it was read
type listings struct {
	mu   sync.Mutex
	kept map[listingKey]listing
}

type listingKey struct {
	profile, extension, voice string
	search                    speech.Search
}

type listing struct {
	page speech.Page
	at   time.Time
}

// Page kept for the key while it is fresh
func (l *listings) get(key listingKey) (speech.Page, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	kept, ok := l.kept[key]
	if !ok || time.Since(kept.at) > listingKept {
		delete(l.kept, key)
		return speech.Page{}, false
	}
	return kept.page, true
}

func (l *listings) put(key listingKey, page speech.Page) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.kept[key] = listing{page: page, at: time.Now()}
}

// Forgets the pages of a profile, whose extensions changed
func (l *listings) drop(profile string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for key := range l.kept {
		if key.profile == profile {
			delete(l.kept, key)
		}
	}
}

// What is wrong with a voice an extension registers that its spec reading does not say
func voiceFaults(spec proto.Message) []string {
	v, ok := spec.(*protocolv1.Voice)
	if !ok {
		return nil
	}
	var out []string
	if v.GetStreams() && v.GetRate() <= 0 {
		out = append(out, "It streams speech but names no rate, so each stream must name its own or it can't be played.")
	}
	for _, format := range v.GetFormats() {
		if !formatWord.MatchString(strings.ToLower(strings.TrimPrefix(strings.TrimSpace(format), "."))) {
			out = append(out, fmt.Sprintf("It says it writes %q, which is no format a file can be named for, so it is left out.", format))
		}
	}
	if v.GetPicks() && !v.GetLists() {
		out = append(out, "It lets the model pick a voice but lists none, so the model has none to pick from.")
	}
	if v.GetLimit() < 0 {
		out = append(out, "It takes fewer than no characters a request, so icebath's own limit is taken.")
	}
	var ids []string
	for _, model := range v.GetModels() {
		if id := strings.TrimSpace(model.GetId()); id == "" {
			out = append(out, "A model it names has no id, so it can't be picked.")
		} else {
			ids = append(ids, id)
		}
	}
	if fallback := v.GetDefaultModel(); fallback != "" && len(ids) > 0 && !slices.Contains(ids, fallback) {
		out = append(out, fmt.Sprintf("Its default model %s is none of the models it names.", fallback))
	}
	return out
}
