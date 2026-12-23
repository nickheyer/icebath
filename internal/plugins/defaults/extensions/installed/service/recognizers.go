package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Timeout limits for starting, feeding, and canceling a live transcription.
const (
	listenStart  = 30 * time.Second
	listenFeed   = 15 * time.Second
	listenCancel = 5 * time.Second
)

// wholeLimit is the maximum audio file size in bytes (protocol frame limit).
const wholeLimit = 64 << 20

// languageCode matches BCP 47 language codes such as en, pt-BR, or zh-Hant, compiled on first use.
var languageCode = lazyRegexp(`^[A-Za-z]{2,3}(-[A-Za-z0-9]{2,8})*$`)

// recognizer adapts an extension Recognizer registration for the speech host.
type recognizer struct {
	s     services
	guest *extensions.Guest
	key   string
	spec  *protocolv1.Recognizer
	// name is the stt.provider key, and title is the display name.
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

// offered converts the recognizer registration into a speech.Recognizer.
func (r recognizer) offered() speech.Recognizer {
	e, needs := r.guest.Extension(), r.spec.GetNeeds()
	out := speech.Recognizer{Name: r.name, Title: r.title, About: cmp.Or(r.spec.GetAbout(), "Provided by extension "+e.Title()), Label: label(r.title, e),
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

// recognizersSection returns the settings section key for an extension's recognizers.
func recognizersSection(extension string) string {
	return extensionsconfig.Of(extension, extensionsconfig.Recognizers)
}

// setting returns a recognizer setting key under the extension's settings section.
func (r recognizer) setting(name string) string {
	return recognizersSection(r.guest.Extension().Name) + "." + r.name + "." + name
}

// picked returns the configured value for a recognizer setting, or "" if unset or invalid as a key.
func (r recognizer) picked(job *speech.Job, name string) string {
	if !config.Named(r.name) || job == nil || job.Config == nil {
		return ""
	}
	return strings.TrimSpace(job.Config.GetString(r.setting(name)))
}

// model returns the configured model or the recognizer's default model.
func (r recognizer) model(job *speech.Job) string {
	if len(r.spec.GetModels()) > 0 {
		if model := r.picked(job, pickedModel); model != "" {
			return model
		}
	}
	return r.spec.GetDefaultModel()
}

// models returns the recognizer's available model choices.
func (r recognizer) models(context.Context, *speech.Job) ([]speech.Pick, error) {
	return modelPicks(r.spec.GetModels()), nil
}

// languages returns deduplicated valid BCP 47 language codes supported by the recognizer.
func (r recognizer) languages() []string {
	var out []string
	codes := languageCode()
	for _, language := range r.spec.GetLanguages() {
		if language = strings.TrimSpace(language); codes.MatchString(language) && !slices.Contains(out, language) {
			out = append(out, language)
		}
	}
	return out
}

// limit returns the recognizer's file size and duration limits, capped at wholeLimit.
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

// transcribe transcribes a complete audio file, passing its extension as the audio format.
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
	err = r.guest.Call(ctx, recognizerKind(), r.key, &protocolv1.Transcribe{Audio: audio, Format: strings.TrimPrefix(filepath.Ext(path), "."),
		Model: hints.Model, Language: hints.Language, Prompt: hints.Prompt}, &transcript, 0)
	if err != nil {
		return named.Failure(err.Error())
	}
	heard := named.Heard(strings.TrimSpace(transcript.GetText()))
	heard.NoSpeech = transcript.GetNoSpeech() || heard.Text == ""
	return heard
}

// listen starts a live transcription session and streams audio chunks to the extension.
func (r recognizer) listen(ctx context.Context, _ *speech.Job, hints speech.Hints, partial func(string)) (speech.Live, error) {
	title := r.guest.Extension().Title()
	var opened protocolv1.ListenOpened
	err := r.guest.Call(ctx, recognizerKind(), r.key, &protocolv1.ListenStart{Language: hints.Language, Prompt: hints.Prompt, Model: hints.Model,
		Rate: speech.LiveRate}, &opened, listenStart)
	if err != nil {
		return nil, err
	}
	handle := opened.GetHandle()
	if handle == "" {
		return nil, fmt.Errorf("Recognizer %s from extension %s started live transcription without a session handle.", r.title, title)
	}
	number := int64(0)
	feed := func(ctx context.Context, pcm []byte, end bool) (speech.Hearing, error) {
		var heard protocolv1.ListenHeard
		err := r.guest.Ask(ctx, recognizerKind(), r.key, &protocolv1.ListenFeed{Handle: handle, Number: number, Pcm: pcm, End: end}, &heard, listenFeed)
		if err != nil {
			return speech.Hearing{}, r.lost(err)
		}
		number++
		if failure := strings.TrimSpace(heard.GetFailure()); failure != "" {
			return speech.Hearing{}, fmt.Errorf("Recognizer %s from extension %s failed: %s", r.title, title, strs.Lower(strs.Full(failure)))
		}
		out := speech.Hearing{Ended: heard.GetEnded() && r.spec.GetEndpoints(), Done: heard.GetDone(), Text: heard.GetText(),
			NoSpeech: heard.GetNoSpeech()}
		for _, words := range heard.GetWords() {
			out.Words = append(out.Words, speech.Words{Text: words.GetText(), Final: words.GetFinal()})
		}
		return out, nil
	}
	abandon := func() {
		r.guest.Ask(context.Background(), recognizerKind(), r.key, &protocolv1.ListenCancel{Handle: handle}, nil, listenCancel)
	}
	fed := speech.Feeding(ctx, r.name, partial, feed, abandon)
	go func() {
		<-fed.Done()
		how, took := fed.How()
		r.s.told.heard(how, took)
	}()
	return fed, nil
}

// lost formats the error when a live transcription stream disconnects, before falling back to full-file transcription.
func (r recognizer) lost(err error) error {
	title := r.guest.Extension().Title()
	switch answered, coded := errors.AsType[*wire.Error](err); {
	case coded && answered.Code == protocolv1.Code_CODE_UNKNOWN:
		return fmt.Errorf("Extension %s restarted while recognizer %s was listening, falling back to full-file transcription.", title, r.title)
	case !r.guest.Running():
		return fmt.Errorf("Extension %s stopped while recognizer %s was listening, falling back to full-file transcription.", title, r.title)
	}
	return fmt.Errorf("Recognizer %s from extension %s disconnected: %s", r.title, title, strs.Lower(strs.Full(err.Error())))
}

// recognizerFaults validates fields in an extension recognizer spec.
func recognizerFaults(spec proto.Message) []string {
	r, ok := spec.(*protocolv1.Recognizer)
	if !ok {
		return nil
	}
	var out []string
	if r.GetEndpoints() && !r.GetLive() {
		out = append(out, "Endpoints is enabled without live mode, so end-of-speech detection cannot stop recordings.")
	}
	switch {
	case r.GetMaxBytes() < 0 || r.GetMaxSeconds() < 0:
		out = append(out, "Negative file size or duration limit, using built-in limits instead.")
	case r.GetMaxBytes() > wholeLimit:
		out = append(out, fmt.Sprintf("Max size %d MB exceeds the %d MB protocol frame limit, so longer recordings will be capped at %d MB.",
			r.GetMaxBytes()>>20, wholeLimit>>20, wholeLimit>>20))
	}
	for _, language := range r.GetLanguages() {
		if !languageCode().MatchString(strings.TrimSpace(language)) {
			out = append(out, fmt.Sprintf("Invalid language code %q (expected BCP 47 like en or pt-BR), ignoring entry.",
				language))
		}
	}
	var ids []string
	for _, model := range r.GetModels() {
		if id := strings.TrimSpace(model.GetId()); id == "" {
			out = append(out, "A listed model is missing an id and cannot be selected.")
		} else {
			ids = append(ids, id)
		}
	}
	if fallback := r.GetDefaultModel(); fallback != "" && len(ids) > 0 && !slices.Contains(ids, fallback) {
		out = append(out, fmt.Sprintf("Default model %s is not in the listed models.", fallback))
	}
	return out
}
