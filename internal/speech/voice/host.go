package voice

import (
	"cmp"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/internal/speech/portaudio"
	surfaces "github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/pkg/audio"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Retry window and pause for reopening a busy microphone after a voice recording releases it.
const (
	resumeFor   = 15 * time.Second
	resumeEvery = time.Second
)

// Reasons a hosted listener ended.
const (
	EndStopped  = "stopped"
	EndFailed   = "failed"
	EndReplaced = "replaced"
)

// Host runs the wake-word listener of the computer running icebath for clients, for voice conversations and for voice mode on this
// computer. One holder owns it at a time, and the machine-wide lock keeps it exclusive with listeners in other icebath processes.
type Host struct {
	speech *speech.Speech

	mu   sync.Mutex
	held *hold
	// retrying is true while a resume retries a busy microphone in the background.
	retrying bool
}

// hold is the armed listener and the stream watching it.
type hold struct {
	id       string
	surface  string
	session  string
	profile  string
	detector *detector
	release  func()
	phrase   string
	engine   string
	external bool
	spec     wakeSpec
	// The stream that hears the listener's detections, guarded by Host.mu: the same client arming again replaces it.
	watch *Watch
	// ending runs the teardown once, whoever asks for it first.
	ending sync.Once
}

// Watch carries a hosted listener's detections to its holder until the listener ends or another stream takes it over.
type Watch struct {
	host   *Host
	woken  chan Woke
	done   chan struct{}
	once   sync.Once
	reason string
}

// Woke is one wake phrase heard by a hosted listener, which pauses until resumed.
type Woke struct {
	Phrase string
	// Profile is the profile whose phrase was heard when profile routing is on.
	Profile string
	// Fresh is true when the wake word starts a new session.
	Fresh   bool
	Session string
}

// Woken delivers detections.
func (w *Watch) Woken() <-chan Woke { return w.woken }

// Done closes when the watch ends; Reason then says why.
func (w *Watch) Done() <-chan struct{} { return w.done }

// Reason returns why the watch ended: EndStopped, EndFailed, or EndReplaced.
func (w *Watch) Reason() string {
	<-w.done
	return w.reason
}

// end closes the watch once with reason.
func (w *Watch) end(reason string) {
	w.once.Do(func() {
		w.reason = reason
		close(w.done)
	})
}

// Leave stops the listener when this watch still holds it, because nobody is left to hear its detections.
func (w *Watch) Leave() {
	h := w.host
	h.mu.Lock()
	held := h.held
	if held == nil || held.watch != w {
		h.mu.Unlock()
		return
	}
	h.held = nil
	h.mu.Unlock()
	held.end(w, EndStopped)
}

// NewHost returns the wake-word host for sp.
func NewHost(sp *speech.Speech) *Host {
	return &Host{speech: sp}
}

// Arm carries the inputs of Host.Arm.
type Arm struct {
	// Settings are the profile's fresh voice settings.
	Settings *speechv1.VoiceReply
	// Surface is the surface or client kind of the caller, matched against wake_word.surface. Empty counts as automatic.
	Surface string
	// Client prefers the client's own microphone when this computer has none.
	Client bool
	// Feed means the caller feeds the listener the audio it hears itself, whatever wake_word.capture says, as voice mode on this
	// computer does with the microphone it records from.
	Feed bool
	// Source is the device the fed audio comes from, reported by Status. The zero value stands for a client's stream.
	Source Device
	// Session is reported with each detection.
	Session string
	// Holder is the holder ID of this client's earlier watch, which this one takes over.
	Holder string
	// Persist turns the wake word on in settings when it is off and the listener can run; it reports whether it wrote the setting.
	Persist func() bool
}

// Armed is the outcome of Host.Arm.
type Armed struct {
	Started bool
	// Reason is WakeUnavailable, WakeDisabled, WakeElsewhere, or WakeOwned when not started.
	Reason string
	Hint   string
	// Holder identifies the holder in later calls.
	Holder string
	Phrase string
	Engine string
	// Surface is the surface or client kind holding the listener.
	Surface   string
	Persisted bool
	// Capture is speechconfig.CaptureLocal or speechconfig.CaptureClient.
	Capture string
	Frame   int
	// Watch carries detections, set when started.
	Watch *Watch
}

// prefersClient reports whether a caller should stream its own microphone when this computer has none: one that asks to, and every
// desktop client, which has a microphone of its own.
func prefersClient(surface string, client bool) bool {
	return client || surfaces.Kind(surface) == surfaces.Desktop
}

// captureFor resolves the audio source of a hosted listener. Under automatic, a working microphone here always wins, and the client's
// own is the fallback only for a caller that prefers it, so a caller that streams nothing is told the real requirement instead of
// waiting on a feed nobody sends.
func captureFor(w *speechv1.Wake, preferClient bool) string {
	switch strings.ToLower(strings.TrimSpace(w.GetCapture())) {
	case speechconfig.CaptureClient:
		return speechconfig.CaptureClient
	case speechconfig.CaptureLocal:
		return speechconfig.CaptureLocal
	}
	if preferClient && !(audio.Loads() && audio.InputReady()) {
		return speechconfig.CaptureClient
	}
	return speechconfig.CaptureLocal
}

// clientSource is the device a listener reports while it hears a client's stream.
var clientSource = Device{Selector: speechconfig.CaptureClient, Name: "client capture", HostAPI: "remote"}

// Arm starts the listener for a holder when the wake word is ready, on, and allowed for the surface. It fails only when the engine or
// microphone cannot start; every refusal is reported in the result.
func (h *Host) Arm(ctx context.Context, in Arm) (Armed, error) {
	w := in.Settings.GetWake()
	capture := captureFor(w, prefersClient(in.Surface, in.Client))
	if in.Feed {
		capture = speechconfig.CaptureClient
	}
	surface := cmp.Or(strings.ToLower(strings.TrimSpace(in.Surface)), speechconfig.AutoWake)
	check := checkWake(h.speech, in.Settings, capture, true)
	// The requirements come first: a gesture on a setup that cannot run must not turn the setting on while nothing listens.
	if !check.Available {
		log.Warn().Msgf("wake.start(%s): unavailable: %s", surface, check.Line())
		return Armed{Reason: WakeUnavailable, Hint: check.Line(), Capture: capture}, nil
	}
	enabled, persisted := w.GetEnabled(), false
	if !enabled && in.Persist != nil && in.Persist() {
		enabled, persisted = true, true
	}
	if !surfaceAllowed(w, enabled, surface) {
		reason := WakeElsewhere
		if !enabled {
			reason = WakeDisabled
		}
		log.Info().Msgf("wake.start(%s): %s (enabled=%t, surface=%q)", surface, reason, enabled, w.GetSurface())
		return Armed{Reason: reason}, nil
	}
	here := profiled(h.speech, in.Settings.GetProfile())
	e, _ := Listener(h.speech, here, w)
	currentSpec := makeWakeSpec(in.Settings, e, here, surface, capture)
	h.mu.Lock()
	if held := h.held; held != nil {
		if in.Holder == "" || held.id != in.Holder {
			h.mu.Unlock()
			return Armed{Reason: WakeOwned, Surface: held.surface}, nil
		}
		if held.spec == currentSpec {
			// The same client re-arms with identical settings: the new stream takes over and the listener resumes.
			watch := h.watch()
			previous := held.watch
			held.watch, held.session = watch, in.Session
			h.mu.Unlock()
			previous.end(EndReplaced)
			if err := held.detector.start(); err != nil {
				watch.Leave()
				return Armed{}, err
			}
			return h.armed(held, watch, persisted), nil
		}
		// Settings changed for the same holder: tear down the stale detector before opening the updated one.
		h.held = nil
		previous := held.watch
		h.mu.Unlock()
		previous.end(EndReplaced)
		done := make(chan struct{})
		held.ending.Do(func() {
			held.detector.closeAnd(func() {
				held.release()
				close(done)
			})
		})
		select {
		case <-done:
		case <-time.After(startTimeout):
			return Armed{}, errors.New(shuttingDown)
		}
	} else {
		h.mu.Unlock()
	}
	release, ok, err := fsx.TryLock(filepath.Join(h.speech.Dir(), "runtime", "wake-word.lock"))
	if err != nil {
		return Armed{}, err
	}
	if !ok {
		return Armed{Reason: WakeOwned, Hint: ErrOwned.Error()}, nil
	}
	hotword, err := e.New(context.WithoutCancel(ctx), WakeFor(h.speech, in.Settings))
	if err != nil {
		release()
		log.Warn().Msgf("wake.start(%s): failed to start listener: %s", surface, err)
		return Armed{}, err
	}
	holderID := cmp.Or(strings.TrimSpace(in.Holder), strs.Random(16))
	held := &hold{id: holderID, surface: surface, session: in.Session, profile: in.Settings.GetProfile(), release: release,
		phrase: w.GetPhrase(), engine: e.Title, external: capture == speechconfig.CaptureClient, spec: currentSpec}
	watch := h.watch()
	held.watch = watch
	source := clientSource
	if in.Feed && (in.Source.Name != "" || in.Source.Error != "") {
		source = in.Source
	}
	d := newDetector(hotword, selector(w.GetInputDevice()), h.failed, held.external, source)
	held.detector = d
	d.onWake = func() { h.woke(held, hotword) }
	h.mu.Lock()
	if other := h.held; other != nil {
		h.mu.Unlock()
		hotword.Close()
		release()
		return Armed{Reason: WakeOwned, Surface: other.surface}, nil
	}
	h.held = held
	h.mu.Unlock()
	if err := d.start(); err != nil {
		watch.Leave()
		return Armed{}, err
	}
	log.Info().Msgf("wake.start(%s): listening for %q (%s) capture=%s frame=%d", surface, held.phrase, held.engine, capture, d.frame)
	return h.armed(held, watch, persisted), nil
}

// watch creates a watch for a holder's stream.
func (h *Host) watch() *Watch {
	return &Watch{host: h, woken: make(chan Woke, 4), done: make(chan struct{})}
}

// armed reports a started listener and the watch that hears it.
func (h *Host) armed(held *hold, watch *Watch, persisted bool) Armed {
	capture := speechconfig.CaptureLocal
	if held.external {
		capture = speechconfig.CaptureClient
	}
	return Armed{Started: true, Holder: held.id, Phrase: held.phrase, Engine: held.engine, Surface: held.surface, Persisted: persisted,
		Capture: capture, Frame: held.detector.frame, Watch: watch}
}

// WakeFor converts the voice settings of a profile into the wake configuration an engine starts or installs with.
func WakeFor(sp *speech.Speech, settings *speechv1.VoiceReply) *speech.Wake {
	w := settings.GetWake()
	wake := &speech.Wake{Speech: sp, Phrase: w.GetPhrase(), Sensitivity: w.GetSensitivity(), Frames: int(w.GetFrames()), Routing: w.GetRouting(),
		Profile: settings.GetProfile(), Settings: w.GetSettings()}
	for _, p := range w.GetProfiles() {
		wake.Profiles = append(wake.Profiles, speech.Phrase{Profile: p.GetProfile(), Phrase: p.GetPhrase()})
	}
	return wake
}

// woke pauses the listener and reports the detection to its current watch.
func (h *Host) woke(held *hold, hotword speech.Hotword) {
	h.mu.Lock()
	current := h.held == held
	watch, session := held.watch, held.session
	h.mu.Unlock()
	if !current {
		return
	}
	held.detector.halt()
	woke := Woke{Phrase: held.phrase, Session: session}
	if matcher, ok := hotword.(speech.Matcher); ok {
		if phrase, profile, matched := matcher.LastMatch(); matched {
			woke.Phrase, woke.Profile = cmp.Or(phrase, held.phrase), profile
		}
	}
	// Read the setting when the phrase is heard so a change made while listening applies.
	woke.Fresh = true
	if cfg := profiled(h.speech, held.profile); cfg != nil {
		woke.Fresh = cfg.GetBool(speechconfig.WakeNewSession)
	}
	log.Info().Msgf("wake.detected: holder=%s profile=%q", held.surface, woke.Profile)
	select {
	case watch.woken <- woke:
	default:
		log.Debug().Msg("wake.detected: the holder has not taken earlier detections; dropping this one")
	}
}

// failed releases the listener after its microphone could not recover.
func (h *Host) failed(d *detector) {
	h.mu.Lock()
	held := h.held
	if held == nil || held.detector != d {
		h.mu.Unlock()
		return
	}
	h.held = nil
	watch := held.watch
	h.mu.Unlock()
	held.end(watch, EndFailed)
}

// end stops the detector for good, closes its engine, releases the machine lock, and ends watch, the stream that heard the listener
// when it left the host. The detector's own lock keeps the engine open under a start, a feed or a pause still in flight, and a
// detector that was closed never starts again, so nothing runs on a closed engine.
func (held *hold) end(watch *Watch, reason string) {
	held.ending.Do(func() {
		held.detector.closeAnd(held.release)
		watch.end(reason)
	})
}

// owned returns the listener when holder holds it.
func (h *Host) owned(holder string) *hold {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held == nil || holder == "" || h.held.id != holder {
		return nil
	}
	return h.held
}

// Disarm stops the holder's listener and reports whether the holder held it.
func (h *Host) Disarm(holder string) bool {
	h.mu.Lock()
	held := h.held
	if held == nil || holder == "" || held.id != holder {
		h.mu.Unlock()
		return false
	}
	h.held = nil
	watch := held.watch
	h.mu.Unlock()
	held.end(watch, EndStopped)
	return true
}

// Pause releases the microphone of the holder's listener, keeping its engine loaded, and reports whether the holder held it.
func (h *Host) Pause(holder string) bool {
	held := h.owned(holder)
	if held == nil {
		return false
	}
	held.detector.halt()
	log.Info().Msg("wake.pause: detector paused")
	return true
}

// Resume reopens the microphone of the holder's paused listener. A microphone still being released by a voice recording is retried in
// the background until it opens, the holder changes, or the retry window passes; then the result is false and final for a lost holder.
func (h *Host) Resume(holder string) bool {
	held := h.owned(holder)
	if held == nil {
		return false
	}
	err := held.detector.start()
	if err == nil {
		log.Info().Msg("wake.resume: detector resumed")
		return true
	}
	// A listener that was stopped meanwhile stays stopped: its holder lost it.
	if errors.Is(err, errStopped) {
		return false
	}
	log.Debug().Msgf("wake resume failed (will retry): %s", err)
	h.mu.Lock()
	if h.retrying || h.held != held {
		h.mu.Unlock()
		return false
	}
	h.retrying = true
	gone := held.watch.Done()
	h.mu.Unlock()
	go func() {
		defer func() {
			h.mu.Lock()
			h.retrying = false
			h.mu.Unlock()
		}()
		reopen(held.detector, gone, func() bool { return h.owned(held.id) == held })
	}()
	return false
}

// Feed pushes 16 kHz PCM into the holder's listener armed for fed audio and reports whether it was taken.
func (h *Host) Feed(holder string, pcm []byte) bool {
	held := h.owned(holder)
	if held == nil || !held.external {
		return false
	}
	held.detector.feed(pcm)
	return true
}

// HostStatus describes the hosted listener for one caller.
type HostStatus struct {
	Listening bool
	Owned     bool
	// Surface is the surface or client kind holding the listener, or empty when none does.
	Surface string
	Check   WakeCheck
	Device  Device
	Hint    string
	Silent  bool
	// Capture is the effective audio source.
	Capture string
	// LocalInput is true when this computer has a microphone.
	LocalInput bool
	Frame      int
}

// Status reports wake-word readiness and the listener state as seen by holder.
func (h *Host) Status(settings *speechv1.VoiceReply, surface, holder string, client bool) HostStatus {
	w := settings.GetWake()
	probe := captureFor(w, prefersClient(surface, client))
	status := HostStatus{Check: checkWake(h.speech, settings, probe, true), Capture: probe, Frame: defaultFrame}
	status.LocalInput = audio.Loads() && audio.InputReady()
	status.Hint = status.Check.Line()
	h.mu.Lock()
	held := h.held
	h.mu.Unlock()
	if held != nil {
		status.Surface, status.Frame = held.surface, held.detector.frame
		status.Owned = holder != "" && held.id == holder
		held.detector.mu.Lock()
		status.Device, status.Silent = held.detector.device, held.detector.silent
		held.detector.mu.Unlock()
		status.Listening = status.Owned && held.detector.running()
		status.Silent = status.Listening && status.Silent
		// The armed listener's source wins over settings, so a client that armed for client capture keeps feeding it.
		if status.Owned && (held.external || status.Listening) {
			status.Capture = speechconfig.CaptureLocal
			if held.external {
				status.Capture = speechconfig.CaptureClient
			}
		}
	} else {
		status.Device = describe(selector(w.GetInputDevice()), portaudio.Input, nil)
	}
	if status.Device.Error != "" && status.Hint == "" && status.Capture == speechconfig.CaptureLocal {
		status.Hint = "The wake word microphone could not be found: " + strings.TrimSuffix(status.Device.Error, ".") +
			". Pick another microphone in wake_word.input_device."
	}
	if status.Silent && status.Hint == "" {
		status.Hint = silentHint(status.Device)
	}
	return status
}

// defaultFrame is the engine frame length reported before any listener is armed: 80 ms at 16 kHz.
const defaultFrame = 1280
