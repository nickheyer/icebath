// Package service offers the voices, recognizers and wake engines that a profile's extension code registers. The settings list them
// while they are read, so listing does not start an extension: the host starts the current profile's extensions when it starts, and a
// session starts its profile's extensions. A streaming voice sends its speech in pieces while it makes them, and a live recognizer
// receives the speech while it is spoken, each over polls that a WebAssembly module handles the same way a program does.
package service

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/speech"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Call kinds for extension voices, recognizers and wake engines.
var (
	voiceKind      = extensions.KindOf(&protocolv1.Voice{})
	recognizerKind = extensions.KindOf(&protocolv1.Recognizer{})
	wakeKind       = extensions.KindOf(&protocolv1.WakeEngine{})
)

// frameLimit is the time limit for one frame in an extension's detector before the listener gives up on it.
const frameLimit = 2 * time.Second

type services struct {
	host *extensions.Extensions
	// speech is the services' registry. Its host reports which voice or recognizer took a name
	speech *speech.Registry
	told   measures
	// listed records when each profile's extensions changed, which makes saved voice pages stale
	listed *listings
}

func Register(registry *speech.Registry, cfg *config.Config, kinds *extensions.Registry, checks *doctor.Registry, metrics *monitoring.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "voice", Spec: &protocolv1.Voice{}, Faults: voiceFaults, Private: true},
		{Noun: "recognizer", Spec: &protocolv1.Recognizer{}, Faults: recognizerFaults, Private: true},
		{Noun: "wake engine", Spec: &protocolv1.WakeEngine{}, Private: true}}})
	s := services{host: kinds.Host(), speech: registry, told: measures{host: metrics}, listed: &listings{changes: map[string]time.Time{}}}
	registry.Register(s)
	cfg.Register(settings{host: s.host})
	checks.Register(s)
	metrics.Register(s.told)
	// A profile's saved extension voice pages are read again after its extensions changed, such as after a restart
	s.host.Listen(s.listed.drop)
}

// running returns the profile's extensions with running code. It returns nil in safe mode or without a profile.
func (s services) running(cfg *config.Config) []*extensions.Guest {
	if extensions.Safe(cfg) {
		return nil
	}
	return s.host.Running(cfg.Profile())
}

// serviceName returns the tts.provider or stt.provider name for an extension's voice or recognizer.
func serviceName(name, key string) string {
	return speech.Normal(cmp.Or(name, key))
}

// label returns an extension service's log name, which also distinguishes it from a same-named service in another extension.
func label(title string, e *extensions.Extension) string {
	return title + " of the extension " + e.Title()
}

// Engines returns the wake engines from the profile's running extensions, which listen where the microphone is. Each counts as installed
// while the profile has the variables it needs
func (s services) Engines(cfg *config.Config) []speech.Engine {
	var out []speech.Engine
	for _, guest := range s.running(cfg) {
		for _, item := range extensions.Specs[protocolv1.WakeEngine](guest) {
			out = append(out, engine(cfg, guest, item))
		}
	}
	return out
}

func engine(cfg *config.Config, guest *extensions.Guest, item extensions.Item[*protocolv1.WakeEngine]) speech.Engine {
	spec, title := item.Spec, guest.Extension().Title()
	name, needs := serviceName(spec.GetName(), item.Key), spec.GetNeeds()
	return speech.Engine{Name: name, Title: cmp.Or(spec.GetTitle(), name), About: cmp.Or(spec.GetAbout(), "From the extension "+title),
		Open: spec.GetOpen(), Rank: 100, Installed: func(*speech.Speech, map[string]string) bool { return extensions.Unset(cfg, needs) == "" },
		New: func(ctx context.Context, wake *speech.Wake) (speech.Hotword, error) {
			profiles := make([]*protocolv1.WakePhrase, 0, len(wake.Profiles))
			for _, p := range wake.Profiles {
				profiles = append(profiles, &protocolv1.WakePhrase{Profile: p.Profile, Phrase: p.Phrase})
			}
			var detector protocolv1.Detector
			err := guest.Call(ctx, wakeKind, item.Key, &protocolv1.WakeOpen{Phrase: wake.Phrase, Sensitivity: wake.Sensitivity, Frames: int32(wake.Frames),
				Profiles: profiles}, &detector, 0)
			if err != nil {
				return nil, err
			}
			if detector.GetFrameLength() <= 0 {
				return nil, fmt.Errorf("The wake engine %s from %s has no frame length.", name, title)
			}
			frame := int(detector.GetFrameLength())
			return &hotword{guest: guest, key: item.Key, handle: detector.GetHandle(), frame: frame, pcm: make([]byte, 0, 2*frame)}, nil
		}}
}

// A wake detector made in an extension, fed each frame through it
type hotword struct {
	guest           *extensions.Guest
	key, handle     string
	frame           int
	pcm             []byte
	phrase, profile string
}

func (h *hotword) FrameLength() int { return h.frame }

func (h *hotword) Process(frame []int16) (bool, error) {
	h.pcm = h.pcm[:0]
	for _, sample := range frame {
		h.pcm = append(h.pcm, byte(sample), byte(uint16(sample)>>8))
	}
	var heard protocolv1.WakeHeard
	if err := h.guest.Ask(context.Background(), wakeKind, h.key, &protocolv1.WakeFrame{Handle: h.handle, Pcm: h.pcm}, &heard, frameLimit); err != nil {
		return false, err
	}
	if heard.GetFired() {
		h.phrase, h.profile = heard.GetPhrase(), heard.GetProfile()
	}
	return heard.GetFired(), nil
}

// The phrase and profile its last fire heard, matched when it named either: a profile heard without its phrase still picks that profile
func (h *hotword) LastMatch() (string, string, bool) {
	return h.phrase, h.profile, h.phrase != "" || h.profile != ""
}

func (h *hotword) Reset() error {
	h.phrase, h.profile = "", ""
	return h.guest.Ask(context.Background(), wakeKind, h.key, &protocolv1.WakeReset{Handle: h.handle}, nil, frameLimit)
}

func (h *hotword) Close() {
	h.guest.Ask(context.Background(), wakeKind, h.key, &protocolv1.WakeClose{Handle: h.handle}, nil, frameLimit)
}

func (s services) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "extensions.speech", Title: "Extension voices and recognizers", Area: doctor.AreaExtensions, Order: 63,
		Run: s.check}}
}

// check finds the voices and recognizers from the profile's running extensions that the profile can't fully use: one with a name that an
// earlier voice or recognizer already has, which is left out, and one with a name that can't be part of a setting's key, so the user
// can't pick its voice, model or language.
func (s services) check(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	host := s.speech.Host()
	var out []doctor.Finding
	taken := func(noun, name, title string, e *extensions.Extension, other string) {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The " + noun + " " + title + " of the extension " + e.Title() +
			" is left out: " + other + " has the name " + name, Key: e.Name + "/" + noun + "/" + name,
			Fix: "Turn off the other in /extensions, or ask whoever wrote " + e.Title() + " to rename the " + noun + "."})
	}
	unpicked := func(noun, name, title string, e *extensions.Extension) {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Settings for the " + noun + " " + title + " from the extension " + e.Title() +
			" are unavailable: its name " + name + " can't be part of a setting's key", Key: e.Name + "/" + noun + "/" + name,
			Fix: "Ask whoever wrote " + e.Title() + " to rename the " + noun + " with lower case letters, digits, - and _."})
	}
	for _, guest := range s.running(cfg) {
		e := guest.Extension()
		for _, item := range extensions.Specs[protocolv1.Voice](guest) {
			spec, name := item.Spec, serviceName(item.Spec.GetName(), item.Key)
			title := cmp.Or(strings.TrimSpace(spec.GetTitle()), name)
			if host != nil {
				if won, ok := host.Voice(cfg, name); ok && won.Label != label(title, e) {
					taken("voice", name, title, e, cmp.Or(won.Label, won.Title))
					continue
				}
			}
			if !config.Named(name) && (spec.GetLists() || len(spec.GetModels()) > 0) {
				unpicked("voice", name, title, e)
			}
		}
		for _, item := range extensions.Specs[protocolv1.Recognizer](guest) {
			spec, name := item.Spec, serviceName(item.Spec.GetName(), item.Key)
			title := cmp.Or(strings.TrimSpace(spec.GetTitle()), name)
			if host != nil {
				if won, ok := host.Recognizer(cfg, name); ok && won.Label != label(title, e) {
					taken("recognizer", name, title, e, cmp.Or(won.Label, won.Title))
					continue
				}
			}
			if !config.Named(name) && (len(spec.GetModels()) > 0 || len(spec.GetLanguages()) > 0) {
				unpicked("recognizer", name, title, e)
			}
		}
	}
	return out, nil
}
