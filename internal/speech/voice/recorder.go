package voice

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/speech/portaudio"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Recordings returns the temporary directory for voice recordings pending transcription.
func Recordings() string { return filepath.Join(os.TempDir(), "icebath_voice") }

// recordingPath returns a unique temporary file path for a new recording.
func recordingPath(ext string) (string, error) {
	dir := Recordings()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("Could not create the recordings folder: %s.", strings.TrimSuffix(err.Error(), "."))
	}
	return filepath.Join(dir, "recording_"+time.Now().Format("20060102_150405.000")+"_"+strs.Random(6)+"."+ext), nil
}

// Maximum age for orphaned temporary recording files before cleanup.
const keepRecordings = time.Hour

// sweep deletes orphaned recording files older than age.
func sweep(age time.Duration) int {
	matches, _ := filepath.Glob(filepath.Join(Recordings(), "recording_*"))
	removed := 0
	for _, path := range matches {
		if info, err := os.Stat(path); err == nil && time.Since(info.ModTime()) > age && os.Remove(path) == nil {
			removed++
		}
	}
	if removed > 0 {
		log.Debug().Msgf("Cleaned up %d old voice recordings", removed)
	}
	return removed
}

// capture stores the recorded audio file path, optional live STT session, and peak RMS level.
type capture struct {
	path string
	live *liveSession
	peak int
}

// recorder captures microphone audio until stopped or silence is detected.
type recorder interface {
	start(ctx context.Context, silenced func()) error
	stop() (capture, error)
	cancel()
	shutdown()
	recording() bool
	// Whether this recorder stops automatically on trailing silence
	autostop() bool
	tune(threshold, duration, cap float64)
}

// limits configures silence detection, max duration, and live STT.
type limits struct {
	threshold float64
	duration  float64
	cap       float64
	// Optional callback to open a live STT session at the capture sample rate
	live func(ctx context.Context, rate int) *liveSession
}

func (l *limits) tune(threshold, duration, cap float64) {
	l.threshold, l.duration, l.cap = threshold, duration, max(0, cap)
}

// termuxRecorder records audio via termux-microphone-record without live silence detection.
type termuxRecorder struct {
	limits
	mu      sync.Mutex
	active  bool
	path    string
	started time.Time
}

func (r *termuxRecorder) autostop() bool { return false }

func (r *termuxRecorder) recording() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active
}

func (r *termuxRecorder) start(context.Context, func()) error {
	mic := termuxMic()
	if mic == "" {
		return errors.New("Recording on Termux needs the termux-api package and the Termux:API app. Run pkg install termux-api, " +
			"then install or update the Termux:API app for Android.")
	}
	if !termuxApp() {
		return errors.New("Recording on Termux needs the Termux:API app for Android. Install or update it.")
	}
	r.mu.Lock()
	if r.active {
		r.mu.Unlock()
		return nil
	}
	r.mu.Unlock()
	path, err := recordingPath("aac")
	if err != nil {
		return err
	}
	argv := []string{mic, "-f", path, "-l", "0", "-e", "aac", "-r", strconv.Itoa(sampleRate), "-c", strconv.Itoa(channels)}
	if out, err := output(argv, 15*time.Second); err != nil {
		detail := ""
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			detail = strings.TrimSpace(strings.ToValidUTF8(string(exit.Stderr), "�"))
		}
		detail = cmp.Or(detail, strings.TrimSpace(strings.ToValidUTF8(string(out), "�")), err.Error())
		return fmt.Errorf("Could not start the Termux microphone: %s.", strings.TrimSuffix(detail, "."))
	}
	r.mu.Lock()
	r.active, r.path, r.started = true, path, time.Now()
	r.mu.Unlock()
	log.Info().Msg("Termux voice recording started")
	return nil
}

// halt stops termux-microphone-record, returning an error only if the command failed to run.
func (r *termuxRecorder) halt() error {
	mic := termuxMic()
	if mic == "" {
		return nil
	}
	if _, err := output([]string{mic, "-q"}, 15*time.Second); err != nil {
		if _, exited := errors.AsType[*exec.ExitError](err); !exited {
			return err
		}
	}
	return nil
}

func (r *termuxRecorder) reset() (bool, string, time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	active, path, started := r.active, r.path, r.started
	r.active, r.path = false, ""
	return active, path, started
}

// stop finishes Termux capture and returns the AAC file, discarding recordings shorter than 0.3s or empty.
func (r *termuxRecorder) stop() (capture, error) {
	active, path, started := r.reset()
	if !active {
		return capture{}, nil
	}
	if err := r.halt(); err != nil {
		return capture{}, err
	}
	info, err := os.Stat(path)
	if path == "" || err != nil || !info.Mode().IsRegular() {
		return capture{}, nil
	}
	if time.Since(started) < 300*time.Millisecond || info.Size() <= 0 {
		os.Remove(path)
		return capture{}, nil
	}
	log.Info().Msgf("Termux voice recording stopped: %s", path)
	return capture{path: path, peak: -1}, nil
}

func (r *termuxRecorder) cancel() {
	_, path, _ := r.reset()
	r.halt()
	if path != "" {
		os.Remove(path)
	}
	log.Info().Msg("Termux voice recording cancelled")
}

func (r *termuxRecorder) shutdown() { r.cancel() }

// audioRecorder captures audio via PortAudio with speech confirmation, silence detection, and max duration.
type audioRecorder struct {
	limits
	mu       sync.Mutex
	stream   *portaudio.Stream
	frames   [][]int16
	rate     int
	silenced func()
	live     *liveSession
	active   bool
	started  time.Time
	peak     int
	// Timestamps for speech confirmation and trailing silence tracking
	spoken       bool
	speechStart  time.Time
	dipStart     time.Time
	silenceStart time.Time
	resumeStart  time.Time
	resumeDip    time.Time
}

const (
	minSpeech   = 300 * time.Millisecond
	maxDip      = 300 * time.Millisecond
	waitSpeech  = 15 * time.Second
	shortestRec = 0.3
)

func (r *audioRecorder) autostop() bool { return true }

func (r *audioRecorder) recording() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active
}

func (r *audioRecorder) resetClocks() {
	r.spoken = false
	r.speechStart, r.dipStart, r.silenceStart, r.resumeStart, r.resumeDip = time.Time{}, time.Time{}, time.Time{}, time.Time{}, time.Time{}
}

// track updates speech confirmation and resets the silence timer when speech resumes.
func (r *audioRecorder) track(rms int, now time.Time) {
	switch {
	case float64(rms) > r.threshold:
		r.dipStart = time.Time{}
		if r.speechStart.IsZero() {
			r.speechStart = now
		} else if !r.spoken && now.Sub(r.speechStart) >= minSpeech {
			r.spoken = true
			log.Debug().Msgf("Speech confirmed (%.2fs above threshold)", now.Sub(r.speechStart).Seconds())
		}
		if !r.spoken {
			r.silenceStart = time.Time{}
			return
		}
		r.resumeDip = time.Time{}
		if r.resumeStart.IsZero() {
			r.resumeStart = now
		} else if now.Sub(r.resumeStart) >= minSpeech {
			r.silenceStart, r.resumeStart = time.Time{}, time.Time{}
		}
	case r.spoken:
		if !r.resumeStart.IsZero() {
			if r.resumeDip.IsZero() {
				r.resumeDip = now
			} else if now.Sub(r.resumeDip) >= maxDip {
				r.resumeStart, r.resumeDip = time.Time{}, time.Time{}
			}
		}
	case !r.speechStart.IsZero():
		if r.dipStart.IsZero() {
			r.dipStart = now
		} else if now.Sub(r.dipStart) >= maxDip {
			log.Debug().Msgf("Speech attempt reset (dip lasted %.2fs)", now.Sub(r.dipStart).Seconds())
			r.speechStart, r.dipStart = time.Time{}, time.Time{}
		}
	}
}

// over reports whether trailing silence, initial speech timeout, or max duration should stop recording.
func (r *audioRecorder) over(rms int, now time.Time) bool {
	elapsed := now.Sub(r.started)
	if r.spoken && float64(rms) <= r.threshold {
		if r.silenceStart.IsZero() {
			r.silenceStart = now
		} else if now.Sub(r.silenceStart).Seconds() >= r.duration {
			log.Info().Msgf("Silence detected (%.1fs), auto-stopping", r.duration)
			return true
		}
	} else if !r.spoken && elapsed >= waitSpeech {
		log.Info().Msgf("No speech within %.0fs, auto-stopping", waitSpeech.Seconds())
		return true
	}
	if r.cap > 0 && elapsed.Seconds() >= r.cap {
		log.Info().Msgf("Max recording length reached (%.0fs), auto-stopping", r.cap)
		return true
	}
	return false
}

// rms computes the root-mean-square level of an audio block.
func rms(block []int16) float64 {
	if len(block) == 0 {
		return 0
	}
	sum := 0.0
	for _, v := range block {
		sum += float64(v) * float64(v)
	}
	return math.Sqrt(sum / float64(len(block)))
}

// block is the PortAudio capture callback that buffers frames, feeds live STT, and checks silence.
func (r *audioRecorder) block(data []int16, _ int, status portaudio.CallbackFlags) portaudio.CallbackResult {
	if status != 0 {
		log.Debug().Msgf("PortAudio input status: %s", status)
	}
	r.mu.Lock()
	if !r.active {
		r.mu.Unlock()
		return portaudio.Continue
	}
	r.frames = append(r.frames, data)
	live := r.live
	r.mu.Unlock()
	if live != nil {
		live.push(speech.PCMBytes(data))
	}
	if len(data) == 0 {
		return portaudio.Abort
	}
	level := int(rms(data))
	r.mu.Lock()
	r.peak = max(r.peak, level)
	var fire func()
	if r.silenced != nil {
		now := time.Now()
		r.track(level, now)
		if r.over(level, now) {
			fire, r.silenced = r.silenced, nil
		}
	}
	r.mu.Unlock()
	if fire != nil {
		go func() {
			defer func() {
				if p := recover(); p != nil {
					log.Error().Msgf("Silence callback failed: %v", p)
				}
			}()
			fire()
		}()
	}
	return portaudio.Continue
}

// ensure verifies the PortAudio input stream is active, reopening it if needed.
func (r *audioRecorder) ensure(pa portaudio.Audio) error {
	r.mu.Lock()
	stream, rate := r.stream, r.rate
	r.mu.Unlock()
	if stream != nil {
		active, err := stream.Active()
		if err == nil && active {
			return nil
		}
		if err != nil {
			log.Debug().Msgf("Audio input stream liveness probe failed: %s", err)
		}
		log.Debug().Msg("Rebuilding inactive audio input stream")
		r.close(3 * time.Second)
	}
	var opened *portaudio.Stream
	var err error
	for attempt := range 2 {
		if opened, err = pa.OpenInput(portaudio.StreamParams{SampleRate: float64(rate), Channels: channels}, r.block); err == nil {
			if err = opened.Start(); err == nil {
				break
			}
			opened.Close()
		}
		opened = nil
		if attempt > 0 || !strings.Contains(strings.ToLower(err.Error()), "timed out") {
			return fmt.Errorf("Could not open the microphone: %s. Check that a microphone is connected and that icebath has permission to use it.", strings.TrimSuffix(err.Error(), "."))
		}
		log.Info().Msg("Audio input stream start timed out, retrying once")
	}
	r.mu.Lock()
	r.stream = opened
	r.mu.Unlock()
	return nil
}

// start opens PortAudio capture at the microphone's default sample rate.
func (r *audioRecorder) start(ctx context.Context, silenced func()) error {
	pa, err := audio()
	switch {
	case err == nil:
	case missingLibrary(err):
		return errors.New(portaudioProblem().Sentence())
	case unloadable(err):
		return errors.New(captureProblem(err).Sentence())
	default:
		return fmt.Errorf("Could not start the sound system: %s.", strings.TrimSuffix(err.Error(), "."))
	}
	r.mu.Lock()
	if r.active {
		r.mu.Unlock()
		return nil
	}
	r.frames, r.started, r.peak, r.silenced = nil, time.Now(), 0, silenced
	r.resetClocks()
	r.rate = inputRate(pa)
	rate := r.rate
	r.mu.Unlock()
	if err := r.ensure(pa); err != nil {
		return err
	}
	var live *liveSession
	if r.limits.live != nil {
		live = r.limits.live(ctx, rate)
	}
	r.mu.Lock()
	r.live, r.active = live, true
	r.mu.Unlock()
	if live != nil {
		go r.endpointed(live)
	}
	log.Info().Msgf("Voice recording started (rate=%d, channels=%d)", rate, channels)
	return nil
}

// endpointed triggers the silence callback when a live STT session detects end of speech.
func (r *audioRecorder) endpointed(live *liveSession) {
	select {
	case <-live.heardEnd():
	case <-live.fed:
		return
	}
	r.mu.Lock()
	var fire func()
	if r.live == live && r.silenced != nil {
		fire, r.silenced = r.silenced, nil
	}
	r.mu.Unlock()
	if fire == nil {
		return
	}
	defer func() {
		if p := recover(); p != nil {
			log.Error().Msgf("Silence callback failed: %v", p)
		}
	}()
	log.Info().Msg("Speech endpoint detected by recognizer, auto-stopping")
	fire()
}

// close stops and closes the PortAudio stream asynchronously with a timeout.
func (r *audioRecorder) close(timeout time.Duration) {
	r.mu.Lock()
	stream := r.stream
	r.stream = nil
	r.mu.Unlock()
	if stream == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		stream.Stop()
		stream.Close()
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		log.Warn().Msgf("Closing audio stream timed out after %.1fs, continuing", timeout.Seconds())
	}
}

// stop writes captured audio to a WAV file, discarding clips that are too short or quiet.
func (r *audioRecorder) stop() (capture, error) {
	r.mu.Lock()
	if !r.active {
		r.mu.Unlock()
		return capture{}, nil
	}
	r.active = false
	frames, rate, peak, live := r.frames, r.rate, r.peak, r.live
	r.frames, r.live = nil, nil
	started := r.started
	r.mu.Unlock()
	if len(frames) == 0 {
		return r.discarded(live, peak)
	}
	var data []int16
	for _, frame := range frames {
		data = append(data, frame...)
	}
	log.Info().Msgf("Voice recording stopped (%.1fs, %d samples)", time.Since(started).Seconds(), len(data))
	if len(data) < int(float64(rate)*shortestRec) {
		log.Debug().Msgf("Recording too short (%d samples), discarding", len(data))
		return r.discarded(live, peak)
	}
	if float64(peak) < r.threshold {
		log.Info().Msgf("Recording too quiet (peak RMS=%d < %d), discarding", peak, int(r.threshold))
		return r.discarded(live, peak)
	}
	path, err := recordingPath("wav")
	if err == nil {
		err = os.WriteFile(path, speech.WAV(speech.PCMBytes(data), rate, channels, sampleBits), 0o600)
	}
	if err != nil {
		if live != nil {
			live.drop()
		}
		return capture{}, err
	}
	if live != nil {
		live.end()
	}
	log.Info().Msgf("WAV written: %s (%d bytes)", path, 44+2*len(data))
	return capture{path: path, live: live, peak: peak}, nil
}

func (r *audioRecorder) discarded(live *liveSession, peak int) (capture, error) {
	if live != nil {
		live.drop()
	}
	return capture{peak: peak}, nil
}

func (r *audioRecorder) discard() {
	r.mu.Lock()
	r.active, r.frames, r.silenced = false, nil, nil
	live := r.live
	r.live = nil
	r.mu.Unlock()
	if live != nil {
		live.drop()
	}
}

func (r *audioRecorder) cancel() {
	r.discard()
	log.Info().Msg("Voice recording cancelled")
}

// shutdown discards active capture and closes the PortAudio stream.
func (r *audioRecorder) shutdown() {
	r.discard()
	r.close(3 * time.Second)
	log.Info().Msg("AudioRecorder shut down")
}

// newRecorder creates a Termux or PortAudio recorder based on environment support.
func newRecorder(live func(ctx context.Context, rate int) *liveSession) recorder {
	base := limits{threshold: speechconfig.DefaultSilence, duration: speechconfig.DefaultSilenceSecs, live: live}
	if termuxCapture() {
		return &termuxRecorder{limits: base}
	}
	return &audioRecorder{limits: base, rate: sampleRate}
}
