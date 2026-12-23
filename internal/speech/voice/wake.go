package voice

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/internal/speech/portaudio"
	surfaces "github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/pkg/audio"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Peak amplitude threshold below which a frame counts as silence
	silencePeak  = 10
	cooldown     = 2 * time.Second
	readPoll     = 50 * time.Millisecond
	stallLimit   = 2 * time.Second
	silenceAlert = 10 * time.Second
	// clientWait is how long a client-capture listener waits for a frame before counting the gap as silence.
	clientWait = 250 * time.Millisecond
	// fedQueue is the number of client-captured frames held for the engine before the oldest is dropped.
	fedQueue = 64
)

var (
	startTimeout = 5 * time.Second
	haltJoin     = 2 * time.Second
)

// ErrOwned indicates another icebath server on this computer holds the wake-word microphone lock.
var ErrOwned = errors.New("Another icebath server on this computer is already listening for the wake word.")

// shuttingDown is the sentence a listener that cannot start because its predecessor still tears down reports.
const shuttingDown = "The previous wake word listener is still shutting down. Try again in a moment."

// silentHint returns troubleshooting advice for a silent microphone.
func silentHint(d Device) string {
	if runtime.GOOS == "darwin" {
		return "Let the program that runs icebath use the microphone in System Settings › Privacy & Security › Microphone, then turn " +
			"the wake word off and on with /wake off and /wake on."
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
		return "Listening on " + label + ". Pick another microphone in wake_word.input_device, then turn the wake word off and on with " +
			"/wake off and /wake on."
	}
	return "Listening on " + label + ". Check that this microphone is selected and unmuted, then turn the wake word off and on with " +
		"/wake off and /wake on."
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
		raw := audio.Linspace(0, float64(n), length+1, true)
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
		for i, x := range audio.Linspace(0, float64(n-1), length, true) {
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

// detector feeds a hotword engine from a PortAudio microphone stream, or from PCM fed to it when fed is set.
type detector struct {
	engine speech.Hotword
	input  any
	onWake func()
	failed func(*detector)
	// fed queues fed frames in place of a microphone, nil for local capture.
	fed chan []int16
	// source is the device reported for fed audio
	source Device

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

// newDetector returns a stopped detector for engine, reading the microphone input names, or the frames fed to it when external, which
// come from source.
func newDetector(engine speech.Hotword, input any, failed func(*detector), external bool, source Device) *detector {
	d := &detector{engine: engine, input: input, failed: failed, frame: engine.FrameLength(), source: source}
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
				return errors.New("The previous wake word microphone stream is still shutting down. Try again in a moment.")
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
	pa, err := portaudio.Open()
	if err != nil {
		if audio.Unloadable(err) || audio.MissingLibrary(err) {
			log.Error().Msgf("wake word: audio libraries unavailable: %s", err)
		}
		return nil, 0, 0, err
	}
	device := describe(d.input, portaudio.Input, &pa)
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

// feed queues fed 16-bit little-endian PCM in engine-sized frames, padding a short tail with silence and dropping the oldest frame when
// the queue is full so detection stays real time.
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

// listen feeds fed frames to the hotword engine until stopped. A gap without frames counts as silence for status but is never reported
// as a dead microphone.
func (d *detector) listen(stop chan struct{}, ready chan error) {
	frame := d.frame
	d.mu.Lock()
	d.device = d.source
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
	log.Info().Msgf("wake word: listening to fed audio (frame=%d, rate=%d)", frame, speech.WakeRate)
	ready <- nil
	defer log.Info().Msg("wake word: fed audio closed")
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
					log.Warn().Msg("wake word: microphone recovery exhausted, turn the wake word off and on to retry")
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

// wakeSpec fingerprints an armed wake-word configuration so changes to profile, engine, access key, phrase, sensitivity, device,
// or routing rebuild the detector.
type wakeSpec struct {
	profile     string
	engine      string
	key         string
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

func makeWakeSpec(settings *speechv1.VoiceReply, e speech.Engine, cfg *config.Config, surface, capture string) wakeSpec {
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
	var keyHash string
	if e.KeyEnv != "" && cfg != nil {
		if val := strings.TrimSpace(cfg.Getenv(e.KeyEnv)); val != "" {
			sum := sha256.Sum256([]byte(val))
			keyHash = hex.EncodeToString(sum[:])
		}
	}
	return wakeSpec{
		profile:     settings.GetProfile(),
		engine:      e.Name,
		key:         keyHash,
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

// profiled loads the config of profile on this computer, or returns nil if the profile is missing.
func profiled(sp *speech.Speech, profile string) *config.Config {
	cfg, err := sp.Profile(profile)
	if err != nil {
		return nil
	}
	return cfg
}

// wakeSettingsMap returns the non-nil settings map from w so EvaluateEngine and WakeModel read only server-provided values.
func wakeSettingsMap(w *speechv1.Wake) map[string]string {
	if s := w.GetSettings(); s != nil {
		return s
	}
	return map[string]string{}
}

// Listener selects the wake-word engine for a profile, returning false if the engine name is unknown.
func Listener(sp *speech.Speech, cfg *config.Config, w *speechv1.Wake) (speech.Engine, bool) {
	return sp.WakeEngine(cfg, w.GetProvider(), sp.WakeModel(cfg, wakeSettingsMap(w)))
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
	// Sentence that tells the fix, naming a slash command or a setting
	Fix string
	// Setting is the key of the setting the fix changes: wake_word.provider, wake_word.input_device, wake_word.capture, stt.provider or
	// tts.provider
	Setting string
}

// Line formats WakeCheck into a single error message, or returns an empty string if ready.
func (c WakeCheck) Line() string {
	if c.Cause == "" {
		return ""
	}
	return strings.TrimSpace("Wake word is not ready: " + c.Cause + ". " + c.Fix)
}

// Readiness returns the proto form of the check.
func (c WakeCheck) Readiness() *speechv1.WakeReadiness {
	return &speechv1.WakeReadiness{Engine: c.Engine, Title: c.Title, Installed: c.Installed, Audio: c.Audio, Input: c.Input, Key: c.Key,
		Stt: c.STT, Tts: c.TTS, Cause: c.Cause, Fix: c.Fix, Setting: c.Setting}
}

// checkWake checks wake-word readiness for the capture source. Client capture does not require a microphone here. hosted marks a
// listener that runs here for a client that can stream its own microphone.
func checkWake(sp *speech.Speech, settings *speechv1.VoiceReply, capture string, hosted bool) WakeCheck {
	w := settings.GetWake()
	check := WakeCheck{Phrase: w.GetPhrase(), Key: true}
	stt := settings.GetRecognition().GetHindrance()
	check.STT = stt == nil
	tts := settings.GetSpeaking().GetHindrance()
	check.TTS = tts == nil || tts.GetLack() == speechv1.Lack_LACK_INSTALL
	here := profiled(sp, settings.GetProfile())
	e, known := Listener(sp, here, w)
	if !known {
		check.Cause, check.Fix = "unknown listener "+w.GetProvider(), "Pick another engine with /wake provider <engine>."
		check.Setting = speechconfig.WakeProvider
		return check
	}
	client := capture == speechconfig.CaptureClient
	check.Engine, check.Title = e.Name, e.Title
	standing := sp.EvaluateEngine(here, wakeSettingsMap(w), w.GetPhrase(), e)
	check.Installed = standing.Installed
	if check.Installed && !client {
		check.Audio = audio.Loads()
		check.Input = check.Audio && audio.InputReady()
	} else if client {
		check.Audio, check.Input = true, true
	}
	check.Key = standing.State != speech.NeedsAccessKey
	switch {
	case standing.Cause != "":
		check.Cause, check.Fix, check.Setting = standing.Cause, standing.Fix, speechconfig.WakeProvider
	case !client && !check.Audio:
		p := audio.CaptureMissing()
		if env := audio.Detect(); len(env.Problems) > 0 {
			p = &env.Problems[0]
		}
		if p == nil {
			p = &audio.Problem{Cause: "the sound system failed to start"}
		}
		check.Cause, check.Fix, check.Setting = p.Cause, p.Fix, speechconfig.WakeCapture
	case !client && !check.Input:
		check.Cause, check.Fix, check.Setting = "no microphone was found", "Connect a microphone and pick it in wake_word.input_device.",
			speechconfig.WakeInput
		if hosted {
			check.Fix = "Connect a microphone to this computer, or set Audio from to The client so your icebath client streams its own."
		}
	case !check.STT:
		check.Cause, check.Fix, check.Setting = stt.GetCause(), Fix(stt, "/recognition"), speechconfig.STTProvider
	case !check.TTS:
		check.Cause, check.Fix, check.Setting = tts.GetCause(), Fix(tts, "/speech"), speechconfig.TTSProvider
	}
	check.Available = check.Cause == ""
	return check
}

// surfaceAllowed reports whether the wake listener may run for the surface asking, which matches the setting when both name the same
// client kind under any of its names.
func surfaceAllowed(w *speechv1.Wake, enabled bool, asking string) bool {
	want := strings.ToLower(strings.TrimSpace(w.GetSurface()))
	return enabled && (want == "" || want == speechconfig.AutoWake || surfaces.Same(want, asking))
}

// Reasons a wake-word start attempt was skipped.
const (
	WakeUnavailable = "unavailable"
	WakeDisabled    = "disabled"
	WakeElsewhere   = "disabled_for_surface"
	WakeOwned       = "owned"
)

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
			log.Warn().Msg("wake: detector could not resume because the microphone is still busy, turn the wake word off and on to retry")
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

// call runs fn and logs a panic in it instead of passing it on.
func call(fn func()) {
	defer func() {
		if r := recover(); r != nil {
			log.Warn().Msgf("voice callback failed: %v", r)
		}
	}()
	fn()
}
