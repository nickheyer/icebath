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
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Time limits for an extension voice: to begin a stream, to answer one poll for its pieces, to cancel a stream, to find its voices, and to
// load or release its model.
const (
	speechStart  = 30 * time.Second
	speechPoll   = 15 * time.Second
	speechCancel = 5 * time.Second
	voiceFind    = 20 * time.Second
	voiceWarm    = 2 * time.Minute
)

// Limits for an extension voice's stream: the PCM bytes buffered ahead of playback, the wait for its first piece, and the wait for each
// later piece.
const (
	streamHeld  = 1 << 20
	streamFirst = 30 * time.Second
	streamStall = 10 * time.Second
)

// streamRank is the extension voice streams' position in the tts.streaming.provider auto order, after icebath's built-in streams.
const streamRank = 100

// listingKept is how long a saved voice page from an extension voice is used before the extension is asked again.
const listingKept = 5 * time.Minute

// voicePages saves the voice pages that extension voices list, in the profile's cache folder. A page stays in use when the extension
// can't be asked again.
var voicePages = &listing.Store[speech.Page]{File: "extension_voices.json"}

// Setting names for an extension voice's or recognizer's picks, each under its own section in the extension's settings.
const (
	pickedVoice    = "voice"
	pickedModel    = "model"
	pickedLanguage = "language"
)

// formatWord matches a file format that a voice can give: lower case letters and digits, like a file name's ending.
var formatWord = regexp.MustCompile(`^[a-z0-9]{1,8}$`)

// One voice an extension registered
type voice struct {
	s     services
	guest *extensions.Guest
	key   string
	spec  *protocolv1.Voice
	// name is the tts.provider value, and title is the name that a user knows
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

// offered returns the voice for the speech host: its whole files, its stream when it streams, its voice catalog when it lists voices, its
// models, and its model loaded when speech turns on, for a voice that keeps a model loaded.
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

// voicesSection returns the settings section for an extension's voice picks.
func voicesSection(extension string) string {
	return extensionsconfig.Of(extension, extensionsconfig.Voices)
}

// setting returns one of the voice's pick settings, under its section in the extension's settings.
func (v voice) setting(name string) string {
	return voicesSection(v.guest.Extension().Name) + "." + v.name + "." + name
}

// picked returns a request's voice: the call's pick, otherwise the user's pick on the voice's page. An empty value selects the voice's default.
func (v voice) picked(job *speech.Job, asked string) string {
	if asked = strings.TrimSpace(asked); asked != "" || !v.spec.GetLists() || !config.Named(v.name) || job.Config == nil {
		return asked
	}
	return strings.TrimSpace(job.Config.GetString(v.setting(pickedVoice)))
}

// model returns a request's model: the user's pick, otherwise the voice's default.
func (v voice) model(job *speech.Job) string {
	if len(v.spec.GetModels()) > 0 && config.Named(v.name) && job.Config != nil {
		if model := strings.TrimSpace(job.Config.GetString(v.setting(pickedModel))); model != "" {
			return model
		}
	}
	return v.spec.GetDefaultModel()
}

// models returns the voice's model picks for its page.
func (v voice) models(context.Context, *speech.Job) ([]speech.Pick, error) {
	return modelPicks(v.spec.GetModels()), nil
}

// modelPicks returns a voice's or recognizer's models in picker form.
func modelPicks(models []*protocolv1.SpeechModel) []speech.Pick {
	var out []speech.Pick
	for _, model := range models {
		if id := strings.TrimSpace(model.GetId()); id != "" {
			out = append(out, speech.Pick{Value: id, Title: cmp.Or(strings.TrimSpace(model.GetTitle()), id), About: strs.Line(model.GetAbout())})
		}
	}
	return out
}

// writes returns the voice's Ogg Opus source for a voice bubble, and its only output format regardless of the request, from its stated
// formats. The Opus is native when the voice writes ogg, opus or any requested format, otherwise it is transcoded from its files. An opus
// file is Ogg Opus, so a voice that writes only opus writes ogg.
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

// synthesize writes the request's speech as one complete file, at the path in the format of its ending, or at that path with the ending
// for the voice's reply format.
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
		return "", fmt.Errorf("the voice %s from the extension %s did not make any speech", v.title, v.guest.Extension().Title())
	}
	path := request.Path
	format := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(audio.GetFormat()), "."))
	switch {
	case format == "" || "."+format == ending:
	case !formatWord.MatchString(format):
		return "", fmt.Errorf("the voice %s from the extension %s answered with speech in the format %q, which is not valid in a file name",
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

// open opens one sentence's stream at the extension and polls it for pieces behind the reader, who plays them in order when they arrive.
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
		return nil, fmt.Errorf("The voice %s from the extension %s began a stream without a handle for requesting its speech.", v.title, title)
	case rate <= 0:
		v.cancel(handle)
		return nil, fmt.Errorf("The voice %s from the extension %s streams without a rate, so its speech can't be played.", v.title, title)
	}
	pieces := speech.NewPieces(rate, streamHeld, streamFirst, streamStall)
	go v.pump(ctx, handle, pieces, began)
	return pieces.PCM(), nil
}

// pump polls the stream for pieces until the last one, forwards each in order, and asks again only after they were taken, so a voice
// that is faster than playback waits at the extension. The stream is canceled at the extension after the pieces were stopped, when the
// user cuts the speech, a voice stalls or icebath stops listening, and monitoring receives the stream's outcome.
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
			why = fmt.Errorf("The voice %s from the extension %s failed mid-sentence: %s", v.title, v.guest.Extension().Title(),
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
			Msgf("The voice %s from the extension %s stalled mid-sentence, so the sentence ends with the speech so far", v.title, v.guest.Extension().Title())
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

// lost returns the user-facing reason that the voice's stream ended before its last piece.
func (v voice) lost(err error) error {
	title := v.guest.Extension().Title()
	switch answered, coded := errors.AsType[*wire.Error](err); {
	case coded && answered.Code == protocolv1.Code_CODE_UNKNOWN:
		return fmt.Errorf("The extension %s started again while its voice %s spoke, so the rest of the sentence was not said.", title, v.title)
	case !v.guest.Running():
		return fmt.Errorf("The extension %s stopped while its voice %s spoke, so the rest of the sentence was not said.", title, v.title)
	}
	return fmt.Errorf("The voice %s from the extension %s stopped mid-sentence: %s", v.title, title, strs.Lower(strs.Full(err.Error())))
}

// cancel cancels a stream at the extension while its code runs, so it stops making unplayed speech.
func (v voice) cancel(handle string) {
	v.guest.Ask(context.Background(), voiceKind, v.key, &protocolv1.SpeechCancel{Handle: handle}, nil, speechCancel)
}

// find returns one voice page that the voice lists for a search. The page is saved in the profile's cache folder, so a reopened picker
// or a repeated find_voices page does not ask the extension each time, and a saved page stays in use while the extension can't answer.
// A page saved before the profile's extensions changed is read again.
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

// ask asks the extension for one voice page that the voice lists for a search.
func (v voice) ask(ctx context.Context, search speech.Search) (speech.Page, error) {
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
	return page, nil
}

// Loads what the voice keeps between requests as speech turns on, starting its extension when it does not run
func (v voice) warm(ctx context.Context, _ *speech.Job) error {
	return v.guest.Call(ctx, voiceKind, v.key, &protocolv1.VoiceWarm{}, nil, voiceWarm)
}

// release releases the voice's loaded model after speech turns off, while its extension runs.
func (v voice) release(ctx context.Context, _ *speech.Job) error {
	if !v.guest.Running() {
		return nil
	}
	return v.guest.Ask(ctx, voiceKind, v.key, &protocolv1.VoiceRelease{}, nil, voiceWarm)
}

// listings records when each profile's extensions last changed, so a voice page saved before then is read again.
type listings struct {
	mu      sync.Mutex
	changes map[string]time.Time
}

// changed returns when the profile's extensions last changed in this process, the zero time when they did not change.
func (l *listings) changed(profile string) time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.changes[profile]
}

// drop records that the profile's extensions changed now.
func (l *listings) drop(profile string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.changes[profile] = time.Now()
}

// voiceFaults returns the problems in an extension's voice spec that the spec reader does not report.
func voiceFaults(spec proto.Message) []string {
	v, ok := spec.(*protocolv1.Voice)
	if !ok {
		return nil
	}
	var out []string
	if v.GetStreams() && v.GetRate() <= 0 {
		out = append(out, "It streams speech without a rate, so each stream must give its own rate or it can't be played.")
	}
	for _, format := range v.GetFormats() {
		if !formatWord.MatchString(strings.ToLower(strings.TrimPrefix(strings.TrimSpace(format), "."))) {
			out = append(out, fmt.Sprintf("It says it writes %q, which is not valid in a file name, so it is left out.", format))
		}
	}
	if v.GetPicks() && !v.GetLists() {
		out = append(out, "It lets the model pick a voice but does not list any voices.")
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
		out = append(out, fmt.Sprintf("Its default model %s is not one of its listed models.", fallback))
	}
	return out
}
