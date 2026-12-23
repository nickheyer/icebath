// Package service registers voices, recognizers, and wake engines provided by profile extensions.
// Listing settings inspects running extensions without starting stopped extensions.
// Streaming voices and live recognizers communicate over polling RPCs supported by both program and WebAssembly extensions.
package service

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Call kinds for extension voices, recognizers and wake engines.
var (
	voiceKind      = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.Voice{}) })
	recognizerKind = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.Recognizer{}) })
	wakeKind       = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.WakeEngine{}) })
)

// frameLimit is the RPC timeout for processing a single wake-engine audio frame.
const frameLimit = 2 * time.Second

type services struct {
	host *extensions.Extensions
	// speech is used to check which voice or recognizer registered a given name.
	speech *speech.Registry
	told   measures
	// listed tracks when each profile's extensions changed to invalidate cached voice pages.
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
	// Invalidate cached voice pages when a profile's extensions change.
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

// label returns a unique log label combining the service title and extension title.
func label(title string, e *extensions.Extension) string {
	return title + " from extension " + e.Title()
}

// Engines returns wake engines registered by running extensions for the profile.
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
	return speech.Engine{Name: name, Title: cmp.Or(spec.GetTitle(), name), About: cmp.Or(spec.GetAbout(), "Provided by extension "+title),
		Open: spec.GetOpen(), Rank: 100, Installed: func(*speech.Speech, map[string]string) bool { return extensions.Unset(cfg, needs) == "" },
		New: func(ctx context.Context, wake *speech.Wake) (speech.Hotword, error) {
			profiles := make([]*protocolv1.WakePhrase, 0, len(wake.Profiles))
			for _, p := range wake.Profiles {
				profiles = append(profiles, &protocolv1.WakePhrase{Profile: p.Profile, Phrase: p.Phrase})
			}
			var detector protocolv1.Detector
			err := guest.Call(ctx, wakeKind(), item.Key, &protocolv1.WakeOpen{Phrase: wake.Phrase, Sensitivity: wake.Sensitivity, Frames: int32(wake.Frames),
				Profiles: profiles}, &detector, 0)
			if err != nil {
				return nil, err
			}
			if detector.GetFrameLength() <= 0 {
				return nil, fmt.Errorf("Wake engine %s from %s returned an invalid frame length.", name, title)
			}
			frame := int(detector.GetFrameLength())
			return &hotword{guest: guest, key: item.Key, handle: detector.GetHandle(), frame: frame, pcm: make([]byte, 0, 2*frame)}, nil
		}}
}

// hotword wraps an extension wake-word detector.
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
	if err := h.guest.Ask(context.Background(), wakeKind(), h.key, &protocolv1.WakeFrame{Handle: h.handle, Pcm: h.pcm}, &heard, frameLimit); err != nil {
		return false, err
	}
	if heard.GetFired() {
		h.phrase, h.profile = heard.GetPhrase(), heard.GetProfile()
	}
	return heard.GetFired(), nil
}

// LastMatch returns the phrase and profile from the last detection, succeeding if either is non-empty.
func (h *hotword) LastMatch() (string, string, bool) {
	return h.phrase, h.profile, h.phrase != "" || h.profile != ""
}

func (h *hotword) Reset() error {
	h.phrase, h.profile = "", ""
	return h.guest.Ask(context.Background(), wakeKind(), h.key, &protocolv1.WakeReset{Handle: h.handle}, nil, frameLimit)
}

func (h *hotword) Close() {
	h.guest.Ask(context.Background(), wakeKind(), h.key, &protocolv1.WakeClose{Handle: h.handle}, nil, frameLimit)
}

func (s services) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "extensions.speech", Title: "Extension voices and recognizers", Area: doctor.AreaExtensions, Order: 63,
		Run: s.check}}
}

// check reports extension voices and recognizers that conflict with an existing name or use invalid setting key characters.
func (s services) check(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	host := s.speech.Host()
	var out []doctor.Finding
	taken := func(noun, name, title string, e *extensions.Extension, other string) {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Extension " + e.Title() + " " + noun + " " + title +
			" was skipped because " + other + " already uses name " + name, Key: e.Name + "/" + noun + "/" + name,
			Fix: "Disable the conflicting extension with /extensions off <name>, or ask the " + e.Title() + " author to rename the " + noun + "."})
	}
	unpicked := func(noun, name, title string, e *extensions.Extension) {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Settings for " + noun + " " + title + " from extension " + e.Title() +
			" are unavailable because name " + name + " contains invalid setting key characters", Key: e.Name + "/" + noun + "/" + name,
			Fix: "Ask the " + e.Title() + " author to rename the " + noun + " using lowercase letters, digits, -, and _."})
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
