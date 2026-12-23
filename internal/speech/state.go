package speech

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Standard status labels used across speech service views and diagnostics.
const (
	InUse        = "In use"
	Ready        = "Ready"
	Free         = "Free"
	NotInstalled = "Not installed"
	NeedsKey     = "Needs an API key"
	NeedsSignIn  = "Needs a sign-in"
	CantRun      = "Can't run here"
)

// Lack classifies the missing prerequisite blocking a speech feature.
type Lack int

const (
	// LacksNothing indicates no action is needed.
	LacksNothing Lack = iota
	// LacksInstall indicates a Python extra must be installed.
	LacksInstall
	// LacksKey indicates an API key is missing.
	LacksKey
	// LacksSignIn indicates provider authentication is required.
	LacksSignIn
	// LacksProgram indicates a system binary must be installed.
	LacksProgram
	// LacksBuild indicates the service is unsupported on this host.
	LacksBuild
	// LacksSetup indicates a required service setting is missing.
	LacksSetup
	// LacksSwitch indicates the feature toggle is disabled.
	LacksSwitch
	// LacksService indicates no valid or ready service is configured.
	LacksService
)

// Hindrance describes a missing prerequisite blocking a speech feature.
type Hindrance struct {
	// Short clause describing the issue (for example, "the local engine is not installed").
	Cause string
	Lack  Lack
	// Affected service ID, or empty if general.
	Service string
	// How to install what is missing: the package manager command when Lack is LacksProgram, and the /programs command that installs
	// the Python extra when Lack is LacksInstall.
	Install string
}

// Sentence formats Cause as a capitalized sentence.
func (h *Hindrance) Sentence() string {
	if h == nil || h.Cause == "" {
		return ""
	}
	return strs.Capital(h.Cause) + "."
}

// Remedy returns an actionable instruction pointing users to place.
func (h *Hindrance) Remedy(place string) string {
	switch h.Lack {
	case LacksInstall:
		if h.Install != "" {
			return "Install it with " + h.Install + "."
		}
		return "Install what it needs with /programs install <program>."
	case LacksKey:
		return "Give it an API key in " + place + "."
	case LacksSignIn:
		return "Sign in to it from " + place + "."
	case LacksProgram:
		return "Install it with " + h.Install + "."
	case LacksBuild:
		return "Pick another service in " + place + "."
	case LacksSetup:
		return "Set it up in " + place + "."
	case LacksSwitch:
		return "Turn it on in " + place + "."
	case LacksService:
		return "Set one up in " + place + "."
	}
	return ""
}

// Standing represents the availability status and any blocking Hindrance for a voice or recognizer.
type Standing struct {
	State string
	// Nil when ready.
	Hindrance *Hindrance
	// Service-reported reason why it is unavailable, or empty when ready.
	Missing string
}

// offer adapts a Voice or Recognizer for shared standing evaluation.
type offer struct {
	name, title string
	local       bool
	setup       Setup
	missing     func() string
}

func (v Voice) offer(j *Job) offer {
	return offer{name: v.Name, title: v.Title, local: v.Local, setup: v.Setup, missing: func() string {
		if v.ready(j) {
			return ""
		}
		return v.Title + " cannot synthesize speech with the current settings."
	}}
}

func (r Recognizer) offer(ctx context.Context, j *Job) offer {
	return offer{name: r.Name, title: r.Title, local: r.Local, setup: r.Setup, missing: func() string { return r.missing(ctx, j) }}
}

// VoiceStanding evaluates availability for voice v, caching results in survey jobs.
func (j *Job) VoiceStanding(v Voice) Standing {
	if j.survey != nil {
		return j.survey.voices.get(v.Name, func() Standing { return j.standing(v.offer(j)) })
	}
	return j.standing(v.offer(j))
}

// RecognizerStanding evaluates availability for recognizer r, caching results in survey jobs.
func (j *Job) RecognizerStanding(ctx context.Context, r Recognizer) Standing {
	if j.survey != nil {
		return j.survey.recognizers.get(r.Name, func() Standing { return j.standing(r.offer(ctx, j)) })
	}
	return j.standing(r.offer(ctx, j))
}

// foundFor is the cache TTL for program and Python checks across consecutive survey calls.
const foundFor = 2 * time.Second

// lookups deduplicates concurrent per-key evaluations within a survey.
type lookups[V any] struct {
	// Creation timestamp and cache key qualifier (such as PATH).
	at   time.Time
	with string
	mu   sync.Mutex
	got  map[string]*lookup[V]
}

// lookup caches a single lazy evaluation result.
type lookup[V any] struct {
	once  sync.Once
	value V
}

// get evaluates look at most once for key and returns the cached result.
func (l *lookups[V]) get(key string, look func() V) V {
	l.mu.Lock()
	if l.got == nil {
		l.got = map[string]*lookup[V]{}
	}
	found := l.got[key]
	if found == nil {
		found = &lookup[V]{}
		l.got[key] = found
	}
	l.mu.Unlock()
	found.once.Do(func() { found.value = look() })
	return found.value
}

// recent caches short-lived host environment lookups across survey jobs.
type recent struct {
	mu                    sync.Mutex
	programs, unsupported *lookups[string]
	pythons               *lookups[bool]
}

// kept returns an existing recent lookup cache if fresh and matching with, or creates a new one.
func kept[V any](r *recent, held **lookups[V], with string) *lookups[V] {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := *held; l != nil && l.with == with && time.Since(l.at) < foundFor {
		return l
	}
	l := &lookups[V]{at: time.Now(), with: with}
	*held = l
	return l
}

// forget clears cached environment lookups after package installation.
func (s *Speech) forget() {
	s.recent.mu.Lock()
	s.recent.programs, s.recent.unsupported, s.recent.pythons = nil, nil, nil
	s.recent.mu.Unlock()
}

// survey caches per-profile lookups during a single status page read.
type survey struct {
	programs            func() *lookups[string]
	pythons             *lookups[bool]
	unsupported         *lookups[string]
	providers           lookups[string]
	credentials         lookups[glanced]
	voices, recognizers lookups[Standing]
}

// standing evaluates setup requirements and runtime readiness to compute a Standing.
func (j *Job) standing(o offer) Standing {
	hinder := func(state, cause string, lack Lack) Standing {
		return Standing{State: state, Hindrance: &Hindrance{Cause: o.title + " " + cause, Lack: lack, Service: o.name}}
	}
	setup := o.setup
	if setup.Extra != "" && !j.Provisioned(setup.Extra) {
		if reason := j.Unsupported(setup.Extra); reason != "" {
			s := hinder(CantRun, "can't run on this computer", LacksBuild)
			s.Missing = reason
			return s
		}
		s := hinder(NotInstalled, "is not installed", LacksInstall)
		s.Hindrance.Install = "/programs install " + setup.Extra
		return s
	}
	if absent := j.AbsentPrograms(setup.Programs); len(absent) > 0 {
		names := make([]string, len(absent))
		for i, p := range absent {
			names[i] = p.Name
		}
		said := strs.And(names)
		s := hinder("Needs "+said, "needs "+said, LacksProgram)
		s.Hindrance.Install = absent[0].Install
		return s
	}
	missing := o.missing()
	if missing == "" {
		if len(setup.Keys) == 0 && setup.SignIn == "" && free(setup.Badge) {
			return Standing{State: Free}
		}
		return Standing{State: Ready}
	}
	var s Standing
	switch {
	case len(setup.Keys) > 0:
		s = hinder(NeedsKey, "needs an API key", LacksKey)
	case setup.SignIn != "":
		s = hinder(NeedsSignIn, "needs a sign-in", LacksSignIn)
	case setup.Needs != "":
		s = hinder("Needs "+setup.Needs, "needs "+setup.Needs, LacksSetup)
	default:
		s = hinder(CantRun, "can't run on this computer", LacksBuild)
	}
	s.Missing = missing
	return s
}

// free reports whether badge indicates a zero-cost service (excluding "free tier").
func free(badge string) bool {
	return strings.Contains(badge, "free") && !strings.Contains(badge, "tier")
}

// Program describes a missing system binary and its install command.
type Program struct {
	Name    string
	Install string
}

// Fallback binary names keyed by primary binary name.
var stands = sync.OnceValue(func() map[string][]string { return map[string][]string{"espeak-ng": {"espeak"}} })

// AbsentPrograms returns any required binaries missing from the profile PATH along with install commands.
func (j *Job) AbsentPrograms(programs []string) []Program {
	var out []Program
	for _, program := range programs {
		found := false
		for _, name := range append([]string{program}, stands()[program]...) {
			if j.Which(name) != "" {
				found = true
				break
			}
		}
		if !found {
			out = append(out, Program{Name: program, Install: systemInstall(program)})
		}
	}
	return out
}

// systemInstall returns the platform package-manager install command for program.
func systemInstall(program string) string {
	switch runtime.GOOS {
	case "darwin":
		return "brew install " + program
	case "windows":
		return "choco install " + program + " -y"
	}
	return "sudo apt install -y " + program
}
