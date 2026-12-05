package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Time limits for an extension recognizer: to begin a live transcription, to answer one feed, and to cancel a transcription.
const (
	listenStart  = 30 * time.Second
	listenFeed   = 15 * time.Second
	listenCancel = 5 * time.Second
)

// wholeLimit is the audio byte limit for one file sent to an extension recognizer: the protocol's frame limit.
const wholeLimit = 64 << 20

// languageCode matches a recognizer's language: a BCP 47 code such as en, pt-BR or zh-Hant.
var languageCode = regexp.MustCompile(`^[A-Za-z]{2,3}(-[A-Za-z0-9]{2,8})*$`)

// One recognizer an extension registered
type recognizer struct {
	s     services
	guest *extensions.Guest
	key   string
	spec  *protocolv1.Recognizer
	// name is the stt.provider value, and title is the name that a user knows
	name, title string
}

func (s services) Recognizers(cfg *config.Config) []speech.Recognizer {
	var out []speech.Recognizer
	for _, guest := range s.running(cfg) {
		for _, item := range extensions.Specs[protocolv1.Recognizer](guest) {
			name := serviceName(item.Spec.GetName(), item.Key)
			r := recognizer{s: s, guest: guest, key: item.Key, spec: item.Spec, name: name,
				title: cmp.Or(strings.TrimSpace(item.Spec.GetTitle()), name)}
			out = append(out, r.offered())
		}
	}
	return out
}

// offered returns the recognizer for the speech host: whole files within its limits, a live transcription when it hears live, the model
// and language picks, and silence trimmed before a file goes to a recognizer that runs elsewhere.
func (r recognizer) offered() speech.Recognizer {
	e, needs := r.guest.Extension(), r.spec.GetNeeds()
	out := speech.Recognizer{Name: r.name, Title: r.title, About: cmp.Or(r.spec.GetAbout(), "From the extension "+e.Title()), Label: label(r.title, e),
		Cloud: r.spec.GetCloud(), Setup: speech.Setup{Keys: needs}, Transcribe: r.transcribe}
	out.Missing = func(_ context.Context, job *speech.Job) string {
		if variable := extensions.Unset(job.Config, needs); variable != "" {
			return variable + " is not set"
		}
		return ""
	}
	out.Model = func(job *speech.Job, model string) string { return strs.Filled(model, r.model(job)) }
	if limit, ok := r.limit(); ok {
		out.Limit = func(context.Context, *speech.Job, string) speech.Limit { return limit }
	}
	if r.spec.GetLive() {
		out.Live = r.listen
	}
	if config.Named(r.name) {
		if len(r.spec.GetLanguages()) > 0 {
			out.Language = func(job *speech.Job) string { return r.picked(job, pickedLanguage) }
			out.Choices = append(out.Choices, speech.Fixed(r.setting(pickedLanguage), r.languages()...))
		}
		if len(r.spec.GetModels()) > 0 {
			out.Choices = append(out.Choices, speech.Choices{Setting: r.setting(pickedModel), List: r.models})
		}
	}
	return out
}

// recognizersSection returns the settings section for an extension's recognizer picks.
func recognizersSection(extension string) string {
	return extensionsconfig.Of(extension, extensionsconfig.Recognizers)
}

// setting returns one of the recognizer's pick settings, under its section in the extension's settings.
func (r recognizer) setting(name string) string {
	return recognizersSection(r.guest.Extension().Name) + "." + r.name + "." + name
}

// picked returns the user's pick for one recognizer setting. It is empty when nothing is picked or the recognizer's name can't key a setting.
func (r recognizer) picked(job *speech.Job, name string) string {
	if !config.Named(r.name) || job == nil || job.Config == nil {
		return ""
	}
	return strings.TrimSpace(job.Config.GetString(r.setting(name)))
}

// model returns the recognizer's model: the user's pick, otherwise the recognizer's default.
func (r recognizer) model(job *speech.Job) string {
	if len(r.spec.GetModels()) > 0 {
		if model := r.picked(job, pickedModel); model != "" {
			return model
		}
	}
	return r.spec.GetDefaultModel()
}

// models returns the recognizer's model picks for its page.
func (r recognizer) models(context.Context, *speech.Job) ([]speech.Pick, error) {
	return modelPicks(r.spec.GetModels()), nil
}

// Languages it hears that are written as codes, each once
func (r recognizer) languages() []string {
	var out []string
	for _, language := range r.spec.GetLanguages() {
		if language = strings.TrimSpace(language); languageCode.MatchString(language) && !slices.Contains(out, language) {
			out = append(out, language)
		}
	}
	return out
}

// limit returns the recognizer's stated file limit, capped at the frame limit. It returns false when the recognizer does not state a
// limit, so the host's upload limit applies.
func (r recognizer) limit() (speech.Limit, bool) {
	bytes, seconds := r.spec.GetMaxBytes(), r.spec.GetMaxSeconds()
	if bytes <= 0 && seconds <= 0 {
		return speech.Limit{}, false
	}
	if bytes <= 0 {
		bytes = speech.UploadCap
	}
	return speech.Limit{Bytes: min(bytes, wholeLimit), Seconds: max(seconds, 0)}, true
}

// transcribe transcribes one complete audio file, and sends its bytes in the format of its file name's ending.
func (r recognizer) transcribe(ctx context.Context, job *speech.Job, path string, hints speech.Hints) speech.Transcript {
	named := speech.Recognizer{Name: r.name}
	if job.Unreadable != nil {
		if reason := job.Unreadable(path); reason != "" {
			return named.Failure(reason)
		}
	}
	audio, err := os.ReadFile(path)
	if err != nil {
		return named.Failure(err.Error())
	}
	var transcript protocolv1.Transcript
	err = r.guest.Call(ctx, recognizerKind, r.key, &protocolv1.Transcribe{Audio: audio, Format: strings.TrimPrefix(filepath.Ext(path), "."),
		Model: hints.Model, Language: hints.Language, Prompt: hints.Prompt}, &transcript, 0)
	if err != nil {
		return named.Failure(err.Error())
	}
	heard := named.Heard(strings.TrimSpace(transcript.GetText()))
	heard.NoSpeech = transcript.GetNoSpeech() || heard.Text == ""
	return heard
}

// listen opens a live transcription at the extension and feeds it through the speech host's feeds: the audio in order, the words heard
// when they arrive, the end of the speech when the recognizer detects it, and a cancel at the extension when icebath stops the
// transcription. Monitoring receives the transcription's outcome.
func (r recognizer) listen(ctx context.Context, _ *speech.Job, hints speech.Hints, partial func(string)) (speech.Live, error) {
	title := r.guest.Extension().Title()
	var opened protocolv1.ListenOpened
	err := r.guest.Call(ctx, recognizerKind, r.key, &protocolv1.ListenStart{Language: hints.Language, Prompt: hints.Prompt, Model: hints.Model,
		Rate: speech.LiveRate}, &opened, listenStart)
	if err != nil {
		return nil, err
	}
	handle := opened.GetHandle()
	if handle == "" {
		return nil, fmt.Errorf("The recognizer %s from the extension %s began a live transcription without a handle for feeding it.", r.title, title)
	}
	number := int64(0)
	feed := func(ctx context.Context, pcm []byte, end bool) (speech.Hearing, error) {
		var heard protocolv1.ListenHeard
		err := r.guest.Ask(ctx, recognizerKind, r.key, &protocolv1.ListenFeed{Handle: handle, Number: number, Pcm: pcm, End: end}, &heard, listenFeed)
		if err != nil {
			return speech.Hearing{}, r.lost(err)
		}
		number++
		if failure := strings.TrimSpace(heard.GetFailure()); failure != "" {
			return speech.Hearing{}, fmt.Errorf("The recognizer %s from the extension %s failed: %s", r.title, title, strs.Lower(strs.Full(failure)))
		}
		out := speech.Hearing{Ended: heard.GetEnded() && r.spec.GetEndpoints(), Done: heard.GetDone(), Text: heard.GetText(),
			NoSpeech: heard.GetNoSpeech()}
		for _, words := range heard.GetWords() {
			out.Words = append(out.Words, speech.Words{Text: words.GetText(), Final: words.GetFinal()})
		}
		return out, nil
	}
	abandon := func() {
		r.guest.Ask(context.Background(), recognizerKind, r.key, &protocolv1.ListenCancel{Handle: handle}, nil, listenCancel)
	}
	fed := speech.Feeding(ctx, r.name, partial, feed, abandon)
	go func() {
		<-fed.Done()
		how, took := fed.How()
		r.s.told.heard(how, took)
	}()
	return fed, nil
}

// lost returns the user-facing reason that the recognizer's live transcription ended before its final words. The recording is then
// transcribed as a complete file.
func (r recognizer) lost(err error) error {
	title := r.guest.Extension().Title()
	switch answered, coded := errors.AsType[*wire.Error](err); {
	case coded && answered.Code == protocolv1.Code_CODE_UNKNOWN:
		return fmt.Errorf("The extension %s started again while its recognizer %s listened, so the recording is transcribed whole.", title, r.title)
	case !r.guest.Running():
		return fmt.Errorf("The extension %s stopped while its recognizer %s listened, so the recording is transcribed whole.", title, r.title)
	}
	return fmt.Errorf("The recognizer %s from the extension %s stopped listening: %s", r.title, title, strs.Lower(strs.Full(err.Error())))
}

// recognizerFaults returns the problems in an extension's recognizer spec that the spec reader does not report.
func recognizerFaults(spec proto.Message) []string {
	r, ok := spec.(*protocolv1.Recognizer)
	if !ok {
		return nil
	}
	var out []string
	if r.GetEndpoints() && !r.GetLive() {
		out = append(out, "It detects when the speaker stops but is not live, so it can't end recordings.")
	}
	switch {
	case r.GetMaxBytes() < 0 || r.GetMaxSeconds() < 0:
		out = append(out, "It takes files of less than nothing, so icebath's own limits are taken.")
	case r.GetMaxBytes() > wholeLimit:
		out = append(out, fmt.Sprintf("It takes files of up to %d MB, more than one request carries, so longer recordings are cut at %d MB.",
			r.GetMaxBytes()>>20, wholeLimit>>20))
	}
	for _, language := range r.GetLanguages() {
		if !languageCode.MatchString(strings.TrimSpace(language)) {
			out = append(out, fmt.Sprintf("It lists the language %q, which is not a language code such as en or pt-BR, so the language is left out.",
				language))
		}
	}
	var ids []string
	for _, model := range r.GetModels() {
		if id := strings.TrimSpace(model.GetId()); id == "" {
			out = append(out, "A model it names has no id, so it can't be picked.")
		} else {
			ids = append(ids, id)
		}
	}
	if fallback := r.GetDefaultModel(); fallback != "" && len(ids) > 0 && !slices.Contains(ids, fallback) {
		out = append(out, fmt.Sprintf("Its default model %s is not one of its listed models.", fallback))
	}
	return out
}
