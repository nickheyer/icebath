package voice

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/speech/portaudio"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	speechv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Peak amplitude threshold below which a frame counts as silence
	silencePeak  = 10
	cooldown     = 2 * time.Second
	startTimeout = 5 * time.Second
	readPoll     = 50 * time.Millisecond
	stallLimit   = 2 * time.Second
	haltJoin     = 2 * time.Second
	silenceAlert = 10 * time.Second
	// clientWait is how long a client-capture listener waits for a frame before counting the gap as silence.
	clientWait = 250 * time.Millisecond
	// fedQueue is the number of client-captured frames held for the engine before the oldest is dropped.
	fedQueue = 64
)

// ErrOwned indicates another icebath terminal already owns the wake-word microphone lock.
var ErrOwned = errors.New("Another icebath terminal is already listening for the wake word.")

// inputSelector parses wake_word.input_device into a device index or name (nil uses the system default).
func inputSelector(text string) any {
	text = strings.TrimSpace(text)
	if text == "" || strings.EqualFold(text, "true") || strings.EqualFold(text, "false") {
		return nil
	}
	if index, err := strconv.Atoi(text); err == nil {
		return index
	}
	return text
}

// Device describes an audio input device resolved from a selector.
type Device struct {
	Selector  any
	Error     string
	Name      string
	Channels  int
	Rate      float64
	HostIndex int
	HostAPI   string
}

// describe inspects the audio input device matching selector.
func describe(selector any, pa *portaudio.Audio) Device {
	d := Device{Selector: selector}
	var a portaudio.Audio
	if pa != nil {
		a = *pa
	} else {
		var err error
		if a, err = audio(); err != nil {
			d.Error = err.Error()
			return d
		}
	}
	info, err := a.Device(selector, portaudio.Input)
	if err != nil {
		d.Error = err.Error()
		return d
	}
	d.Name, d.Channels, d.Rate, d.HostIndex = info.Name, info.MaxInputChannels, info.DefaultSampleRate, info.HostAPI
	if host, err := a.HostAPI(info.HostAPI); err == nil {
		d.HostAPI = host.Name
	}
	return d
}

// silentHint returns troubleshooting advice for a silent microphone.
func silentHint(d Device) string {
	if runtime.GOOS == "darwin" {
		return "Let your terminal or the icebath desktop app use the microphone in System Settings › Privacy & Security › Microphone, " +
			"then turn Listen off and on."
	}
	label := strings.TrimSpace(d.Name)
	if label == "" {
		if d.Selector == nil {
			label = "the default microphone"
		} else {
			label = "the microphone " + fmt.Sprint(d.Selector)
		}
	}
	if host := strings.TrimSpace(d.HostAPI); host != "" {
		label += " through " + host
	}
	if runtime.GOOS == "windows" {
		return "Listening on " + label + ". Pick another Microphone, then toggle Listen off and on."
	}
	return "Listening on " + label + ". Check that this microphone is selected and unmuted, then toggle Listen off and on."
}

// resample converts an input audio frame to length samples via averaging or linear interpolation.
func resample(frame []int16, length int) []int16 {
	n := len(frame)
	if n == length {
		return append([]int16(nil), frame...)
	}
	out := make([]int16, length)
	if n == 0 {
		return out
	}
	values := make([]float64, length)
	if n > length {
		raw := linspace(0, float64(n), length+1, true)
		edges := make([]int, len(raw))
		for i, e := range raw {
			edges[i] = int(math.Floor(e))
		}
		for i := range length {
			lo, hi := edges[i], n
			if i+1 < length {
				hi = edges[i+1]
			}
			sum := float64(frame[lo])
			for _, v := range frame[min(lo+1, hi):hi] {
				sum += float64(v)
			}
			values[i] = sum / float64(edges[i+1]-edges[i])
		}
	} else {
		for i, x := range linspace(0, float64(n-1), length, true) {
			j := int(math.Floor(x))
			if j >= n-1 {
				values[i] = float64(frame[n-1])
				continue
			}
			values[i] = float64(frame[j]) + (float64(frame[j+1])-float64(frame[j]))*(x-float64(j))
		}
	}
	for i, v := range values {
		out[i] = int16(min(max(math.RoundToEven(v), math.MinInt16), math.MaxInt16))
	}
	return out
}

// detector feeds a hotword engine from a PortAudio microphone stream, or from PCM a remote client streams in when fed is set.
type detector struct {
	engine speech.Hotword
	input  any
	onWake func()
	failed func(*detector)
	// fed queues client-captured frames in place of a microphone, nil for local capture.
	fed chan []int16

	mu      sync.Mutex
	device  Device
	stop    chan struct{}
	done    chan struct{}
	stream  *portaudio.Stream
	silent  bool
	quiet   int
	last    time.Time
	firing  bool
	skipped bool

	// life serializes starting, stopping, feeding and closing, so the engine is never closed under a start, a feed or the loop, and a
	// closed detector never starts again.
	life   sync.Mutex
	closed bool
	// frame is the engine's frame length, read once so nothing asks an engine for it that may be closing.
	frame int
}

// errStopped is what start returns for a detector that was closed.
var errStopped = errors.New("The wake word listener was stopped.")

// newDetector returns a stopped detector for engine, reading the microphone input names, or the frames a client feeds when external.
func newDetector(engine speech.Hotword, input any, failed func(*detector), external bool) *detector {
	d := &detector{engine: engine, input: input, failed: failed, frame: engine.FrameLength()}
	if external {
		d.fed = make(chan []int16, fedQueue)
	}
	return d
}

func (d *detector) running() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.done == nil {
		return false
	}
	select {
	case <-d.done:
		return false
	default:
		return true
	}
}

// start opens the microphone and starts the hotword detection loop. A detector that was closed stays stopped and returns errStopped.
func (d *detector) start() error {
	d.life.Lock()
	defer d.life.Unlock()
	if d.closed {
		return errStopped
	}
	d.mu.Lock()
	prevStop, prevDone := d.stop, d.done
	d.mu.Unlock()
	if prevStop != nil && prevDone != nil {
		select {
		case <-prevStop:
			select {
			case <-prevDone:
			case <-time.After(startTimeout):
				return errors.New("Previous wake word microphone stream is still shutting down.")
			}
		default:
		}
	}
	if d.running() {
		return nil
	}
	ready := make(chan error, 1)
	d.mu.Lock()
	d.stop, d.done = make(chan struct{}), make(chan struct{})
	stop, done := d.stop, d.done
	d.mu.Unlock()
	go func() {
		failed := d.run(stop, ready)
		close(done)
		// The loop is over when the failure is reported, so whoever tears the listener down never waits for this goroutine.
		if failed && d.failed != nil {
			d.failed(d)
		}
	}()
	select {
	case err := <-ready:
		if err != nil {
			d.end()
			return fmt.Errorf("Could not open the wake word microphone: %s.", strings.TrimSuffix(err.Error(), "."))
		}
		return nil
	case <-time.After(startTimeout):
		d.end()
		return errors.New("Timed out opening the wake word microphone after " + strs.Span(startTimeout) + ".")
	}
}

// halt stops the reader loop and aborts the stream if it hangs. The engine stays loaded for the next start.
func (d *detector) halt() {
	d.life.Lock()
	defer d.life.Unlock()
	d.end()
}

// close stops the reader loop for good and closes the engine. The engine closes only once the loop has let go of it: a loop still
// inside the audio library after its stream was aborted keeps the engine until it returns.
func (d *detector) close() {
	d.closeAnd(nil)
}

// closeAnd stops the reader loop for good, closes the engine, and runs after only once the reader loop and engine teardown complete.
func (d *detector) closeAnd(after func()) {
	d.life.Lock()
	defer d.life.Unlock()
	if d.closed {
		if after != nil {
			d.mu.Lock()
			done := d.done
			d.mu.Unlock()
			if done == nil {
				after()
			} else {
				select {
				case <-done:
					after()
				default:
					go func() {
						<-done
						after()
					}()
				}
			}
		}
		return
	}
	d.closed = true
	if d.end() {
		d.engine.Close()
		if after != nil {
			after()
		}
		return
	}
	d.mu.Lock()
	done := d.done
	d.mu.Unlock()
	go func() {
		<-done
		d.engine.Close()
		if after != nil {
			after()
		}
	}()
}

// end stops the reader loop, aborts the stream if the loop hangs in a read, and reports whether the loop is over. The caller holds
// d.life.
func (d *detector) end() bool {
	d.mu.Lock()
	stop, done := d.stop, d.done
	if stop != nil {
		select {
		case <-stop:
		default:
			close(stop)
		}
	}
	d.mu.Unlock()
	if done == nil {
		return true
	}
	select {
	case <-done:
		return true
	case <-time.After(haltJoin):
	}
	d.mu.Lock()
	stream := d.stream
	d.mu.Unlock()
	if stream != nil {
		stream.Abort()
	}
	// An aborted read returns at once. The loop closes its stream and ends on its next look at stop.
	select {
	case <-done:
		return true
	case <-time.After(haltJoin):
		return false
	}
}

// open starts a PortAudio input stream sized to one hotword engine frame.
func (d *detector) open(frame int) (*portaudio.Stream, int, int, error) {
	pa, err := audio()
	if err != nil {
		if unloadable(err) || missingLibrary(err) {
			log.Error().Msgf("wake word: audio libraries unavailable: %s", err)
		}
		return nil, 0, 0, err
	}
	device := describe(d.input, &pa)
	d.mu.Lock()
	d.device = device
	d.mu.Unlock()
	rate := speech.WakeRate
	if device.Rate > 0 && !math.IsInf(device.Rate, 0) {
		rate = int(math.RoundToEven(device.Rate))
	}
	length := max(1, int(math.RoundToEven(float64(frame*rate)/speech.WakeRate)))
	selector, defaultRate := "default", "unknown"
	if d.input != nil {
		selector = fmt.Sprintf("%#v", d.input)
	}
	if device.Rate != 0 {
		defaultRate = strconv.FormatFloat(device.Rate, 'f', -1, 64)
	}
	log.Info().Msgf("wake word: opening microphone device=%s selector=%s hostapi=%s default_rate=%s capture_rate=%d engine_rate=%d",
		cmp.Or(device.Name, "system default"), selector, cmp.Or(device.HostAPI, "unknown"), defaultRate, rate, speech.WakeRate)
	stream, err := pa.OpenInput(portaudio.StreamParams{Device: d.input, SampleRate: float64(rate), BlockSize: length, Channels: 1}, nil)
	if err == nil {
		if err = stream.Start(); err != nil {
			stream.Close()
		}
	}
	if err != nil {
		log.Error().Msgf("wake word: failed to open microphone: %s", err)
		return nil, 0, 0, err
	}
	return stream, rate, length, nil
}

// read waits for a full frame while watching the stop channel so wedged devices cannot hang.
func (d *detector) read(stream *portaudio.Stream, length int, stop chan struct{}) ([]int16, bool, error) {
	if _, err := stream.ReadAvailable(); err != nil {
		return nil, false, err
	}
	if !d.skipped {
		stalled := time.Duration(0)
		for {
			n, err := stream.ReadAvailable()
			if err != nil {
				return nil, false, err
			}
			if n >= length {
				break
			}
			select {
			case <-stop:
				return nil, false, nil
			case <-time.After(readPoll):
			}
			if stalled += readPoll; stalled >= stallLimit {
				log.Warn().Msgf("wake word: read_available stuck below frame length for %.1fs, switching to blocking reads", stalled.Seconds())
				d.skipped = true
				break
			}
		}
	}
	data, _, err := stream.Read(length)
	return data, err == nil, err
}

// hush tracks consecutive near-silent frames and logs a warning once silenceAlert is reached.
func (d *detector) hush(frame []int16, alert int) {
	peak := 0
	for _, v := range frame {
		peak = max(peak, int(math.Abs(float64(v))))
	}
	if peak <= silencePeak {
		if d.quiet++; d.quiet == alert {
			d.mu.Lock()
			d.silent = true
			device := d.device
			d.mu.Unlock()
			if len(frame) > 0 {
				log.Warn().Msgf("wake word: microphone produces only silence (peak<=%d for %ds); %s", silencePeak, int(silenceAlert.Seconds()),
					silentHint(device))
			}
		}
		return
	}
	if d.quiet != 0 {
		d.mu.Lock()
		if d.silent {
			log.Info().Msg("wake word: microphone is producing audio again")
		}
		d.silent = false
		d.mu.Unlock()
		d.quiet = 0
	}
}

// fire invokes the wake callback outside the cooldown window.
func (d *detector) fire() {
	if time.Since(d.last) < cooldown {
		log.Debug().Msg("wake word: ignoring detection during cooldown")
		return
	}
	d.last = time.Now()
	log.Info().Msg("wake word: wake phrase detected")
	d.mu.Lock()
	if d.firing {
		d.mu.Unlock()
		return
	}
	d.firing = true
	d.mu.Unlock()
	go func() {
		defer func() {
			d.mu.Lock()
			d.firing = false
			d.mu.Unlock()
		}()
		call(d.onWake)
	}()
}

// feed queues client-captured 16-bit little-endian PCM in engine-sized frames, padding a short tail with silence and dropping the oldest
// frame when the queue is full so detection stays real time.
func (d *detector) feed(pcm []byte) {
	d.life.Lock()
	defer d.life.Unlock()
	length := d.frame
	if d.closed || d.fed == nil || length <= 0 {
		return
	}
	samples := make([]int16, len(pcm)/2)
	for i := range samples {
		samples[i] = int16(binary.LittleEndian.Uint16(pcm[2*i:]))
	}
	for start := 0; start < len(samples); start += length {
		chunk := make([]int16, length)
		copy(chunk, samples[start:min(start+length, len(samples))])
		select {
		case d.fed <- chunk:
			continue
		default:
		}
		select {
		case <-d.fed:
		default:
		}
		select {
		case d.fed <- chunk:
		default:
		}
	}
}

// listen feeds client-captured frames to the hotword engine until stopped. A gap without frames counts as silence for status but is never
// reported as a dead microphone.
func (d *detector) listen(stop chan struct{}, ready chan error) {
	frame := d.frame
	d.mu.Lock()
	d.device = Device{Selector: speechconfig.CaptureClient, Name: "client capture", HostAPI: "remote"}
	d.mu.Unlock()
	// Frames queued before this arm belong to an earlier listen and must not fire now.
	for drained := false; !drained; {
		select {
		case <-d.fed:
		default:
			drained = true
		}
	}
	d.engine.Reset()
	log.Info().Msgf("wake word: listening to client capture (frame=%d, rate=%d)", frame, speech.WakeRate)
	ready <- nil
	defer log.Info().Msg("wake word: client capture closed")
	alert := max(1, int(silenceAlert.Seconds()*speech.WakeRate/float64(max(1, frame))))
	wait := time.NewTimer(clientWait)
	defer wait.Stop()
	for {
		select {
		case <-stop:
			return
		case <-wait.C:
			d.hush(nil, alert)
		case data := <-d.fed:
			d.hush(data, alert)
			fired, err := d.engine.Process(data)
			if err != nil {
				log.Debug().Msgf("wake word: engine error: %s", err)
			} else if fired {
				d.fire()
			}
		}
		wait.Reset(clientWait)
	}
}

// run reads audio frames, feeds the hotword engine, and recovers from transient stream errors.
func (d *detector) run(stop chan struct{}, ready chan error) (failed bool) {
	if d.fed != nil {
		d.listen(stop, ready)
		return false
	}
	frame := d.frame
	stream, rate, length, err := d.open(frame)
	if err != nil {
		ready <- err
		return false
	}
	d.mu.Lock()
	d.stream = stream
	d.mu.Unlock()
	d.engine.Reset()
	log.Info().Msgf("wake word: listening (frame=%d, rate=%d)", frame, speech.WakeRate)
	ready <- nil
	retries := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}
	alert := max(1, int(silenceAlert.Seconds()*speech.WakeRate/float64(max(1, frame))))
	defer func() {
		d.mu.Lock()
		if d.stream != nil {
			d.stream.Abort()
			d.stream.Close()
			d.stream = nil
		}
		d.mu.Unlock()
		log.Info().Msg("wake word: stream closed")
	}()
	stopped := func() bool {
		select {
		case <-stop:
			return true
		default:
			return false
		}
	}
	for !stopped() {
		data, ok, err := d.read(stream, length, stop)
		if err != nil {
			log.Warn().Msgf("wake word: stream read error: %s", err)
			stream.Abort()
			stream.Close()
			d.mu.Lock()
			d.stream = nil
			d.mu.Unlock()
			stream = nil
			for len(retries) > 0 && stream == nil && !stopped() {
				delay := retries[0]
				retries = retries[1:]
				log.Warn().Msgf("wake word: reopening microphone in %.1fs", delay.Seconds())
				select {
				case <-stop:
				case <-time.After(delay):
					if stream, rate, length, err = d.open(frame); err != nil {
						log.Warn().Msgf("wake word: microphone reopen failed: %s", err)
						stream = nil
					}
				}
			}
			if stream == nil {
				if !stopped() {
					log.Warn().Msg("wake word: microphone recovery exhausted, toggle wake word to retry")
					return true
				}
				return false
			}
			d.mu.Lock()
			d.stream, d.silent = stream, false
			d.mu.Unlock()
			d.quiet = 0
			d.engine.Reset()
			continue
		}
		if !ok {
			d.hush(nil, alert)
			continue
		}
		if rate != speech.WakeRate {
			data = resample(data, frame)
		}
		d.hush(data, alert)
		fired, err := d.engine.Process(data)
		if err != nil {
			log.Debug().Msgf("wake word: engine error: %s", err)
			continue
		}
		if fired {
			d.fire()
		}
	}
	return false
}

// listener wraps an active wake-word detector and its machine-wide file lock.
// wakeSpec fingerprints an armed wake-word configuration so changes to profile, engine, phrase, sensitivity, device, or routing rebuild the detector.
type wakeSpec struct {
	profile     string
	engine      string
	phrase      string
	sensitivity float64
	frames      int32
	device      string
	surface     string
	capture     string
	routing     bool
	routes      string
	extra       string
}

func makeWakeSpec(settings *speechv1.VoiceReply, engineName, surface, capture string) wakeSpec {
	w := settings.GetWake()
	var routes []string
	for _, p := range w.GetProfiles() {
		routes = append(routes, p.GetProfile()+"="+strings.TrimSpace(p.GetPhrase()))
	}
	var extra []string
	for k, v := range w.GetSettings() {
		extra = append(extra, k+"="+v)
	}
	slices.Sort(extra)
	return wakeSpec{
		profile:     settings.GetProfile(),
		engine:      engineName,
		phrase:      strings.TrimSpace(w.GetPhrase()),
		sensitivity: w.GetSensitivity(),
		frames:      w.GetFrames(),
		device:      strings.TrimSpace(w.GetInputDevice()),
		surface:     strings.ToLower(strings.TrimSpace(surface)),
		capture:     capture,
		routing:     w.GetRouting(),
		routes:      strings.Join(routes, "\x00"),
		extra:       strings.Join(extra, "\x00"),
	}
}

type listener struct {
	detector *detector
	release  func()
	phrase   string
	engine   string
	surface  string
	spec     wakeSpec
	// gone closes when the listener stops or fails, ending any resume retry.
	gone chan struct{}
	// retrying is true while a resume retries a busy microphone in the background.
	retrying atomic.Bool
}

// engine selects the wake-word engine for the given voice settings.
func (m *Mode) engine(settings *speechv1.VoiceReply) (speech.Engine, bool) {
	return Listener(m.speech, Here(m.speech, settings.GetProfile()), settings.GetWake())
}

// Here loads the profile config on this machine, or returns nil if the profile is missing.
func Here(sp *speech.Speech, profile string) *config.Config {
	cfg, err := sp.Profile(profile)
	if err != nil {
		return nil
	}
	return cfg
}

// Listener selects the wake-word engine for a profile, returning false if the engine name is unknown.
func Listener(sp *speech.Speech, cfg *config.Config, w *speechv1.Wake) (speech.Engine, bool) {
	model := false
	for _, e := range sp.Engines(cfg) {
		if e.Model != "" && strings.TrimSpace(w.GetSettings()[e.Model]) != "" {
			model = true
		}
	}
	return sp.WakeEngine(cfg, w.GetProvider(), model)
}

// WakeCheck describes whether wake-word listening can run and why not if unavailable.
type WakeCheck struct {
	Available bool
	// Selected engine name and display title
	Engine, Title string
	Phrase        string
	Installed     bool
	Audio         bool
	Input         bool
	Key           bool
	STT           bool
	// TTS is true when text to speech is ready or installs on first use, since a wake word without spoken replies goes unanswered
	TTS bool
	// Short clause explaining why listening is unavailable, or empty
	Cause string
	// Actionable fix referencing the relevant wake-word settings row
	Fix string
	// Target settings row (AtListener, AtMicrophone, AtRecognition, or AtSpeaking) and first action label
	Row, First string
}

// Settings row identifiers on the wake-word page.
const (
	AtListener    = "listener"
	AtMicrophone  = "microphone"
	AtRecognition = "recognition"
	AtSpeaking    = "speaking"
)

// Line formats WakeCheck into a single error message, or returns an empty string if ready.
func (c WakeCheck) Line() string {
	if c.Cause == "" {
		return ""
	}
	return strings.TrimSpace("Wake word is not ready: " + c.Cause + ". " + c.Fix)
}

func supported(sp *speech.Speech, e speech.Engine) bool {
	return e.Supported == nil || e.Supported(sp)
}

func installed(sp *speech.Speech, e speech.Engine, w *speechv1.Wake) bool {
	if e.Installed == nil {
		return supported(sp, e)
	}
	return e.Installed(sp, w.GetSettings())
}

// inputReady reports whether at least one audio input device is available.
func inputReady() bool {
	pa, err := audio()
	if err != nil {
		return false
	}
	if devices, err := pa.Devices(); err == nil {
		for _, d := range devices {
			if d.MaxInputChannels > 0 {
				return true
			}
		}
	}
	d, err := pa.Device(nil, portaudio.Input)
	return err == nil && d.MaxInputChannels > 0
}

// Standing status strings shared between engine rows and WakeCheck.
const (
	NeedsAccessKey = "Needs an access key"
	NeedsModelFile = "Needs a model file"
)

// Standing summarizes a wake-word engine's readiness on this machine.
type Standing struct {
	State, Cause, Fix, First string
}

// EngineStanding evaluates a wake-word engine's readiness on this computer without installing anything. cfg is the profile as this
// computer holds it, nil when it holds none: the engine runs here and reads its access key from those keys, never from the keys of the
// server that sent w.
func EngineStanding(sp *speech.Speech, cfg *config.Config, w *speechv1.Wake, e speech.Engine) Standing {
	switch {
	case !installed(sp, e, w) && !supported(sp, e):
		var others []string
		for _, other := range sp.Engines(cfg) {
			if other.Name != e.Name && supported(sp, other) {
				others = append(others, other.Title)
			}
		}
		s := Standing{State: speech.CantRun, Cause: e.Title + " is not available for this computer", First: "Pick another listener"}
		if len(others) > 0 {
			s.Fix = "Select " + strs.Or(others) + " in Listener."
		}
		return s
	case e.Model != "" && strings.TrimSpace(w.GetSettings()[e.Model]) == "":
		return Standing{State: NeedsModelFile, Cause: fmt.Sprintf("%s is missing a model file for \"%s\"", e.Title, w.GetPhrase()),
			Fix: "Add a model file in Listener, or select Automatic.", First: "Give " + e.Title + " a model file"}
	case !Keyed(cfg, e):
		fix := "Add an access key for this computer in Listener."
		if e.KeyLink != "" {
			fix = "Add an access key from " + e.KeyLink + " for this computer in Listener."
		}
		return Standing{State: NeedsAccessKey, Cause: e.Title + " needs an access key on this computer", Fix: fix,
			First: "Give " + e.Title + " its access key"}
	case !installed(sp, e, w):
		return Standing{State: speech.NotInstalled, Cause: e.Title + " is not installed", Fix: "Install it from Listener.", First: "Install " + e.Title}
	}
	return Standing{State: speech.Ready}
}

// Keyed reports whether the engine has the access key it needs on this computer, where cfg is the profile as this computer holds it: the
// same keys the engine reads when it starts here. An engine that needs no key is always keyed.
func Keyed(cfg *config.Config, e speech.Engine) bool {
	return e.KeyEnv == "" || cfg != nil && strings.TrimSpace(cfg.Getenv(e.KeyEnv)) != ""
}

// CheckWake checks wake-word readiness on this computer's microphone (engine, audio, microphone, speech to text, and text to speech)
// without installing anything.
func CheckWake(sp *speech.Speech, settings *speechv1.VoiceReply) WakeCheck {
	return checkWake(sp, settings, speechconfig.CaptureLocal, false)
}

// checkWake checks wake-word readiness for the capture source. Client capture needs no microphone here. hosted marks a listener this
// computer runs for a remote app, which can stream its own microphone when this computer has none.
func checkWake(sp *speech.Speech, settings *speechv1.VoiceReply, capture string, hosted bool) WakeCheck {
	w := settings.GetWake()
	check := WakeCheck{Phrase: w.GetPhrase(), Key: true}
	stt := settings.GetRecognition().GetHindrance()
	check.STT = stt == nil
	tts := settings.GetSpeaking().GetHindrance()
	check.TTS = tts == nil || tts.GetLack() == speechv1.Lack_LACK_INSTALL
	here := Here(sp, settings.GetProfile())
	e, known := Listener(sp, here, w)
	if !known {
		check.Cause, check.Fix, check.Row, check.First = "unknown listener "+w.GetProvider(), "Select another engine in Listener.", AtListener, "Pick another listener"
		return check
	}
	client := capture == speechconfig.CaptureClient
	check.Engine, check.Title = e.Name, e.Title
	check.Installed = installed(sp, e, w)
	if check.Installed && !client {
		check.Audio = audioLoads()
		check.Input = check.Audio && inputReady()
	}
	standing := EngineStanding(sp, here, w, e)
	check.Key = standing.State != NeedsAccessKey
	switch {
	case standing.Cause != "":
		check.Cause, check.Fix, check.Row, check.First = standing.Cause, standing.Fix, AtListener, standing.First
	case !client && !check.Audio:
		p := captureMissing()
		if p == nil {
			p = &Problem{Cause: "the sound system failed to start"}
		}
		check.Cause, check.Fix, check.First = p.Cause, p.Fix, "Make the sound system start"
	case !client && !check.Input:
		check.Cause, check.Fix, check.Row, check.First = "no microphone was found", "Connect a microphone and select it in Microphone.", AtMicrophone,
			"Connect a microphone"
		if hosted {
			check.Fix = "Connect a microphone to this computer, or set Audio from to The app so the desktop app streams its own."
		}
	case !check.STT:
		check.Cause, check.Fix, check.Row, check.First = stt.GetCause(), Fix(stt, "Speech to text"), AtRecognition, "Set up speech to text"
	case !check.TTS:
		check.Cause, check.Fix, check.Row, check.First = tts.GetCause(), Fix(tts, "Text to speech"), AtSpeaking, "Set up text to speech"
	}
	check.Available = check.Cause == ""
	return check
}

// WakeCheck checks wake-word readiness against the most recently fetched settings.
func (m *Mode) WakeCheck() WakeCheck {
	return CheckWake(m.speech, m.Settings())
}

// surfaceAllowed reports whether the wake listener may run on this surface.
func surfaceAllowed(w *speechv1.Wake, enabled bool, surface string) bool {
	want := strings.ToLower(strings.TrimSpace(w.GetSurface()))
	return enabled && (want == "" || want == speechconfig.AutoWake || want == strings.ToLower(strings.TrimSpace(surface)))
}

// Reasons a wake-word start attempt was skipped.
const (
	WakeUnavailable = "unavailable"
	WakeDisabled    = "disabled"
	WakeElsewhere   = "disabled_for_surface"
	WakeOwned       = "owned"
)

// WakeStart reports the outcome of a StartWake call.
type WakeStart struct {
	Started bool
	Reason  string
	Hint    string
	Phrase  string
	Engine  string
}

// StartWake acquires the machine-wide lock and starts wake-word listening on surface if enabled and ready.
func (m *Mode) StartWake(ctx context.Context, surface string, enabled bool) WakeStart {
	settings := m.Settings()
	w := settings.GetWake()
	check := m.WakeCheck()
	if !check.Available {
		log.Warn().Msgf("wake.start(%s): unavailable: %s", surface, check.Line())
		return WakeStart{Reason: WakeUnavailable, Hint: check.Line()}
	}
	enabled = enabled || w.GetEnabled()
	if !surfaceAllowed(w, enabled, surface) {
		reason := WakeElsewhere
		if !enabled {
			reason = WakeDisabled
		}
		log.Info().Msgf("wake.start(%s): %s (enabled=%t, surface=%q)", surface, reason, enabled, w.GetSurface())
		return WakeStart{Reason: reason}
	}
	e, _ := m.engine(settings)
	currentSpec := makeWakeSpec(settings, e.Name, surface, speechconfig.CaptureLocal)
	m.mu.Lock()
	if l := m.wake; l != nil {
		if l.spec == currentSpec {
			m.mu.Unlock()
			if err := l.detector.start(); err != nil {
				return WakeStart{Reason: WakeUnavailable, Hint: err.Error()}
			}
			return WakeStart{Started: true, Phrase: l.phrase, Engine: l.engine}
		}
		m.mu.Unlock()
		m.StopWake()
	} else {
		m.mu.Unlock()
	}
	release, ok, err := fsx.TryLock(filepath.Join(m.speech.Dir(), "runtime", "wake-word.lock"))
	if err != nil {
		return WakeStart{Reason: WakeUnavailable, Hint: err.Error()}
	}
	if !ok {
		return WakeStart{Reason: WakeOwned, Hint: ErrOwned.Error()}
	}
	hotword, err := e.New(context.WithoutCancel(ctx), wakeFor(m.speech, settings))
	if err != nil {
		release()
		log.Warn().Msgf("wake.start(%s): failed to start listener: %s", surface, err)
		return WakeStart{Reason: WakeUnavailable, Hint: err.Error()}
	}
	routed := w.GetRouting()
	d := newDetector(hotword, inputSelector(w.GetInputDevice()), m.wakeFailed, false)
	l := &listener{detector: d, release: release, phrase: w.GetPhrase(), engine: e.Title, surface: surface, spec: currentSpec,
		gone: make(chan struct{})}
	d.onWake = func() {
		if !m.pauseWake() {
			return
		}
		phrase, profile := l.phrase, ""
		if matcher, ok := hotword.(speech.Matcher); ok {
			if p, owner, matched := matcher.LastMatch(); matched {
				phrase, profile = cmp.Or(p, l.phrase), owner
			}
		}
		log.Info().Msgf("wake.detected: profile=%q", profile)
		// Read NewSession when triggered so recent changes take effect immediately
		fresh := m.Settings().GetWake().GetNewSession()
		if m.events.Woke != nil {
			call(func() { m.events.Woke(phrase, profile, routed, fresh) })
		}
	}
	m.mu.Lock()
	m.wake = l
	m.mu.Unlock()
	if err := d.start(); err != nil {
		m.StopWake()
		return WakeStart{Reason: WakeUnavailable, Hint: err.Error()}
	}
	log.Info().Msgf("wake.start(%s): listening for %q (%s)", surface, l.phrase, l.engine)
	return WakeStart{Started: true, Phrase: l.phrase, Engine: l.engine}
}

// wakeFailed releases the wake listener and file lock after unrecoverable microphone failure.
func (m *Mode) wakeFailed(d *detector) {
	m.mu.Lock()
	l := m.wake
	if l == nil || l.detector != d {
		m.mu.Unlock()
		return
	}
	m.wake = nil
	m.mu.Unlock()
	close(l.gone)
	d.closeAnd(l.release)
}

// StopWake stops wake-word listening and releases the file lock.
func (m *Mode) StopWake() (string, string, bool) {
	m.mu.Lock()
	l := m.wake
	m.wake = nil
	m.mu.Unlock()
	if l == nil {
		return "", "", false
	}
	close(l.gone)
	l.detector.closeAnd(l.release)
	return l.phrase, l.engine, true
}

// pauseWake temporarily stops microphone capture while keeping the hotword engine loaded.
func (m *Mode) pauseWake() bool {
	m.mu.Lock()
	l := m.wake
	m.mu.Unlock()
	if l == nil {
		return false
	}
	l.detector.halt()
	return true
}

// resumeWake restarts wake-word listening after a recording, retrying in the background while the microphone is busy.
func (m *Mode) resumeWake() {
	m.mu.Lock()
	l := m.wake
	m.mu.Unlock()
	if l == nil || l.detector.running() {
		return
	}
	err := l.detector.start()
	if err == nil {
		return
	}
	log.Debug().Msgf("wake resume failed (will retry): %s", err)
	if !l.retrying.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer l.retrying.Store(false)
		reopen(l.detector, l.gone, func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.wake == l
		})
	}()
}

// reopen restarts a paused detector whose microphone is still being released by a voice recording, trying once a second until it opens,
// gone closes, current reports that the listener changed hands, or the retry window passes.
func reopen(d *detector, gone <-chan struct{}, current func() bool) {
	tick := time.NewTicker(resumeEvery)
	defer tick.Stop()
	deadline := time.NewTimer(resumeFor)
	defer deadline.Stop()
	for {
		select {
		case <-gone:
			return
		case <-deadline.C:
			log.Warn().Msg("wake: detector could not resume because the microphone is still busy; toggle the wake word off and on to retry")
			return
		case <-tick.C:
			if !current() || d.running() {
				return
			}
			switch err := d.start(); {
			case err == nil:
				log.Info().Msg("wake: detector resumed after retry")
				return
			case errors.Is(err, errStopped):
				return
			}
		}
	}
}

// ResumeWake resumes wake-word listening after a false wake trigger.
func (m *Mode) ResumeWake() { m.resumeWake() }

// WakeState summarizes the current wake-word listener status.
type WakeState struct {
	Listening bool
	Silent    bool
	Phrase    string
	Engine    string
	Enabled   bool
	Check     WakeCheck
	Device    Device
	Hint      string
}

func (m *Mode) WakeStatus() WakeState {
	w := m.Settings().GetWake()
	check := m.WakeCheck()
	state := WakeState{Phrase: check.Phrase, Engine: check.Title, Enabled: w.GetEnabled(), Check: check, Hint: check.Line()}
	m.mu.Lock()
	l := m.wake
	m.mu.Unlock()
	if l != nil {
		state.Listening = l.detector.running()
		l.detector.mu.Lock()
		state.Silent, state.Device = state.Listening && l.detector.silent, l.detector.device
		l.detector.mu.Unlock()
		state.Phrase, state.Engine = l.phrase, l.engine
	} else {
		state.Device = describe(inputSelector(w.GetInputDevice()), nil)
	}
	if state.Device.Error != "" && state.Hint == "" {
		state.Hint = "Wake word microphone not found. Pick another Microphone: " + strings.TrimSuffix(state.Device.Error, ".") + "."
	}
	if state.Silent && state.Hint == "" {
		state.Hint = silentHint(state.Device)
	}
	return state
}
