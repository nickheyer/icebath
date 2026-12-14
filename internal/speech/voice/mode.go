// Package voice manages local microphone recording, audio playback, barge-in detection, and wake-word listening.
package voice

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/portaudio"
	speechv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1/speechv1connect"
)

// Consecutive silent recordings before voice mode exits automatically.
const silentLimit = 3

// Maximum runes of spoken text retained to filter speaker echo during barge-in.
const spokenKeep = 3000

// Events defines callbacks invoked from voice mode goroutines.
type Events struct {
	// Current state: listening, transcribing, or idle
	Status func(state string)
	// Interim text from live streaming transcription
	Partial func(text string)
	// Final transcribed user speech
	Transcript func(text string)
	// Voice mode ended by a stop phrase
	Stopped func(text string)
	// Voice mode ended after three consecutive silent recordings
	Silent func()
	// User interrupted an active response by speaking over it
	Interrupted func()
	// Wake phrase detected; routed indicates per-profile matching and fresh indicates starting a new session
	Woke func(phrase, profile string, routed, fresh bool)
	// Program installation declined by user, disabling voice mode
	Refused func(program string)
}

// Mode coordinates voice recording, playback, barge-in detection, and wake-word monitoring.
type Mode struct {
	speech  *speech.Speech
	backend *backend
	events  Events
	player  *player

	mu       sync.Mutex
	settings *speechv1.VoiceReply
	// Continuous recording state: active, stopping during transcription, rearming after transcript
	active   bool
	stopping bool
	restart  bool
	rec      recorder
	silent   int
	gen      int
	// Probe reporting whether the agent is busy so silent cycles during a reply do not count
	busy func() bool
	// Active response turn, speech synthesizer, and full-duplex barge-in listener
	reply        *Turn
	turn         *speaker
	duplex       bool
	duplexOff    bool
	duplexStream *portaudio.Stream
	duplexCancel context.CancelFunc
	duplexWG     sync.WaitGroup
	closed       bool
	spoken       []rune
	// True if active speech was cut off and the next message should note the interruption
	interrupted bool
	wake        *listener
}

// New creates a voice Mode backed by the speech service and cleans up stale temporary recordings.
func New(sp *speech.Speech, client speechv1connect.SpeechServiceClient, profile func() string, events Events) *Mode {
	m := &Mode{speech: sp, backend: &backend{client: client, profile: profile}, events: events}
	m.backend.refused = func(program string) {
		if m.events.Refused != nil {
			m.events.Refused(program)
		}
	}
	m.player = &player{speech: sp, volume: m.beepVolume}
	go sweep(keepRecordings)
	return m
}

// SessionOf sets the callback that returns the active session ID for install prompts.
func (m *Mode) SessionOf(session func() string) {
	m.backend.session = session
}

func (m *Mode) beepVolume() float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return min(1, max(0, m.settings.GetMode().GetBeepVolume()))
}

func (m *Mode) mode() *speechv1.Mode {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.settings.GetMode()
}

// Refresh reloads voice settings for the active profile from the speech service.
func (m *Mode) Refresh(ctx context.Context) (*speechv1.VoiceReply, error) {
	reply, err := m.backend.voice(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.settings = reply
	m.mu.Unlock()
	return reply, nil
}

// Settings returns the most recently fetched voice settings.
func (m *Mode) Settings() *speechv1.VoiceReply {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.settings
}

// StopPhrase reports whether text matches any configured stop phrase.
func (m *Mode) StopPhrase(text string) bool {
	return speech.StopPhrase(m.mode().GetStopPhrases(), text)
}

// Busy sets a callback that reports whether the agent is currently generating a response.
func (m *Mode) Busy(probe func() bool) {
	m.mu.Lock()
	m.busy = probe
	m.mu.Unlock()
}

// debug logs voice diagnostics when debug logging is enabled in voice settings.
func (m *Mode) debug(text string) {
	if m.mode().GetDebug() {
		log.Info().Msg("Voice: " + text)
	}
}

func (m *Mode) beep(frequency, count int) {
	if !m.mode().GetBeep() {
		return
	}
	m.player.beep(frequency, 0.12, count)
}

func call(fn func()) {
	defer func() {
		if r := recover(); r != nil {
			log.Warn().Msgf("voice callback failed: %v", r)
		}
	}()
	fn()
}

func (m *Mode) status(state string) {
	if m.events.Status != nil {
		call(func() { m.events.Status(state) })
	}
}

// live opens a streaming transcription session when live STT is enabled.
func (m *Mode) live(ctx context.Context, rate int) *liveSession {
	if !m.Settings().GetRecognition().GetLive() {
		return nil
	}
	m.mu.Lock()
	gen := m.gen
	m.mu.Unlock()
	session, err := m.backend.listen(ctx, rate, func(text string) {
		m.mu.Lock()
		current := gen == m.gen
		m.mu.Unlock()
		if current && m.events.Partial != nil {
			call(func() { m.events.Partial(text) })
		}
	})
	if err != nil {
		log.Debug().Msgf("Live STT session did not open: %s", err)
		return nil
	}
	if session != nil {
		log.Info().Msgf("Live STT streaming (%s)", session.provider)
	}
	return session
}

// Recording reports whether audio capture is currently active.
func (m *Mode) Recording() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active
}

// Transcribing reports whether a stopped recording is awaiting transcription.
func (m *Mode) Transcribing() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stopping
}

// Record starts capturing audio until silence or Stop, returning false if a previous recording is still transcribing.
func (m *Mode) Record(ctx context.Context, restart bool) (bool, error) {
	m.mu.Lock()
	if m.active {
		m.mu.Unlock()
		m.debug("start_continuous: already active, nothing to do")
		return true, nil
	}
	if m.stopping {
		m.mu.Unlock()
		m.debug("start_continuous: busy; stop or transcription is in progress")
		return false, nil
	}
	m.active, m.restart = true, restart
	m.gen++
	if restart {
		m.silent = 0
	}
	if m.rec == nil {
		m.rec = newRecorder(m.live)
	}
	rec := m.rec
	mode := m.settings.GetMode()
	m.mu.Unlock()
	// Interrupt active playback and pause wake-word listening before opening the microphone
	m.drop()
	m.pauseWake()
	rec.tune(float64(mode.GetSilenceThreshold()), mode.GetSilenceDuration(), mode.GetMaxRecording())
	m.debug(fmt.Sprintf("start_continuous: begin (threshold=%d, duration=%gs)", mode.GetSilenceThreshold(), mode.GetSilenceDuration()))
	m.beep(880, 1)
	if err := rec.start(ctx, func() { m.silenced(ctx) }); err != nil {
		log.Error().Msgf("failed to start continuous recording: %s", err)
		m.debug(fmt.Sprintf("start_continuous: rec.start raised %s", err))
		m.mu.Lock()
		m.active = false
		m.mu.Unlock()
		m.resumeWake()
		return false, err
	}
	m.status("listening")
	return true, nil
}

// Stop ends active recording and optionally transcribes the captured audio.
func (m *Mode) Stop(ctx context.Context, transcribe bool) {
	m.mu.Lock()
	if !m.active {
		m.mu.Unlock()
		return
	}
	m.active = false
	rec := m.rec
	track := transcribe && !m.restart
	m.stopping = rec != nil
	if !track {
		m.silent = 0
	}
	m.mu.Unlock()
	if rec == nil {
		m.stopped()
		return
	}
	if transcribe {
		m.status("transcribing")
		got, err := rec.stop()
		if err != nil {
			log.Warn().Msgf("failed to stop recorder: %s", err)
			rec.cancel()
			got = capture{}
		}
		// Release the microphone for wake-word detection while transcription runs
		m.resumeWake()
		go func() {
			text, stop, said := m.heard(ctx, got, heardStop)
			if stop {
				m.halt(true, said)
			}
			if text != "" && m.events.Transcript != nil {
				call(func() { m.events.Transcript(text) })
			}
			if track {
				held := m.held()
				m.mu.Lock()
				limit, _ := m.tally(text != "" || stop, held, "stop_continuous")
				m.mu.Unlock()
				if limit {
					m.halt(false, "")
				}
			}
			m.stopped()
		}()
		return
	}
	rec.cancel()
	m.stopped()
}

// stopped clears the stopping flag, plays the stop tone, and resumes wake-word listening.
func (m *Mode) stopped() {
	m.mu.Lock()
	m.stopping = false
	m.mu.Unlock()
	m.beep(660, 2)
	m.status("idle")
	m.resumeWake()
}

// held reports whether silent cycles should be ignored because speech is playing or the agent is busy.
func (m *Mode) held() (held bool) {
	if m.speaking() {
		return true
	}
	m.mu.Lock()
	probe := m.busy
	m.mu.Unlock()
	defer func() {
		if recover() != nil {
			held = false
		}
	}()
	return probe != nil && probe()
}

// tally updates the consecutive silence counter under m.mu and returns true if the limit is reached.
func (m *Mode) tally(spoke, held bool, where string) (bool, int) {
	if spoke {
		m.silent = 0
		return false, 0
	}
	if held {
		m.debug(where + ": silent cycle ignored (agent busy or TTS playing)")
		return false, m.silent
	}
	m.silent++
	if count := m.silent; count >= silentLimit {
		m.silent = 0
		return true, count
	}
	return false, m.silent
}

// halt notifies the app that voice mode stopped due to a stop phrase or repeated silence.
func (m *Mode) halt(stop bool, said string) {
	switch {
	case stop && m.events.Stopped != nil:
		call(func() { m.events.Stopped(said) })
	case m.events.Silent != nil:
		call(m.events.Silent)
	}
}

// ending configures logging for how a recording stopped.
type ending struct {
	where, failed, halts string
	trace                bool
}

var (
	heardStop    = ending{where: "stop_continuous", failed: "failed to stop/transcribe recorder: %s", halts: "ending voice mode"}
	heardSilence = ending{where: "_continuous_on_silence", failed: "continuous transcription failed: %s", halts: "ending loop", trace: true}
)

// heard transcribes a finished recording, removes its temp file, and falls back to file transcription if live STT yields nothing.
func (m *Mode) heard(ctx context.Context, got capture, e ending) (string, bool, string) {
	if got.path == "" {
		if got.live != nil {
			got.live.drop()
		}
		return "", false, ""
	}
	defer os.Remove(got.path)
	var t speech.Transcript
	if got.live != nil {
		if t = got.live.finish(speech.FinishTimeout); !t.Success || strings.TrimSpace(t.Text) == "" && !t.Filtered {
			reason := "empty"
			if t.Error != "" {
				reason = t.Error
			}
			log.Info().Msgf("Live STT returned an empty transcript (%s), transcribing the recording", reason)
			got.live = nil
		}
	}
	if got.live == nil {
		var err error
		if t, err = m.backend.transcribe(ctx, got.path); err != nil {
			log.Warn().Msgf(e.failed, err)
			if e.trace {
				m.debug(fmt.Sprintf("%s: transcribe raised %s", e.where, err))
			}
			return "", false, ""
		}
	}
	text := strings.TrimSpace(t.Text)
	if e.trace {
		m.debug(fmt.Sprintf("%s: transcribe -> success=%t text=%q err=%q", e.where, t.Success, text, t.Error))
	}
	if !t.Success || text == "" || t.Filtered {
		return "", false, ""
	}
	if m.StopPhrase(text) {
		m.debug(fmt.Sprintf("%s: stop phrase %q, %s", e.where, text, e.halts))
		return "", true, text
	}
	return text, false, ""
}

// silenced handles the silence callback by stopping capture, transcribing audio, and rearming or halting.
func (m *Mode) silenced(ctx context.Context) {
	m.debug("_continuous_on_silence: fired")
	m.mu.Lock()
	if !m.active {
		m.mu.Unlock()
		m.debug("_continuous_on_silence: loop is inactive, stopping")
		return
	}
	rec := m.rec
	m.mu.Unlock()
	if rec == nil {
		m.debug("_continuous_on_silence: no recorder active, stopping")
		return
	}
	m.status("transcribing")
	got, err := rec.stop()
	if err != nil {
		log.Warn().Msgf("continuous silence callback failed: %s", err)
		return
	}
	m.debug(fmt.Sprintf("_continuous_on_silence: rec.stop -> %q (peak_rms=%d)", got.path, got.peak))
	m.beep(660, 2)
	text, stop, said := m.heard(ctx, got, heardSilence)
	held := text == "" && !stop && m.held()
	m.mu.Lock()
	if !m.active {
		m.mu.Unlock()
		m.debug("_continuous_on_silence: stopped during transcription, skipping restart")
		return
	}
	limit, silent := m.tally(text != "" || stop, held, "_continuous_on_silence")
	m.mu.Unlock()
	if text != "" && m.events.Transcript != nil {
		call(func() { m.events.Transcript(text) })
	}
	if stop || limit {
		reason := fmt.Sprintf("%d silent cycles", silent)
		if stop {
			reason = "stop phrase"
		}
		m.debug("_continuous_on_silence: halting (" + reason + ")")
		m.mu.Lock()
		m.active, m.silent = false, 0
		m.mu.Unlock()
		m.halt(stop, said)
		rec.cancel()
		m.status("idle")
		m.resumeWake()
		return
	}
	m.rearm(ctx, rec, silent)
}

// rearm waits for active playback to finish, then restarts recording or exits if auto-restart is disabled.
func (m *Mode) rearm(ctx context.Context, rec recorder, silent int) {
	if m.speaking() {
		m.debug("_continuous_on_silence: waiting for TTS to finish")
		deadline := time.Now().Add(time.Minute)
		for m.speaking() && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
		time.Sleep(300 * time.Millisecond)
		if !m.Recording() {
			m.debug("_continuous_on_silence: stopped while waiting for TTS")
			return
		}
	}
	m.mu.Lock()
	restart := m.restart
	if !restart {
		m.active = false
	}
	m.mu.Unlock()
	if !restart {
		m.debug("_continuous_on_silence: auto_restart=False, stopping loop")
		m.status("idle")
		m.resumeWake()
		return
	}
	m.debug(fmt.Sprintf("_continuous_on_silence: restarting loop (no_speech=%d)", silent))
	m.beep(880, 1)
	if err := rec.start(ctx, func() { m.silenced(ctx) }); err != nil {
		log.Error().Msgf("failed to restart continuous recording: %s", err)
		m.debug(fmt.Sprintf("_continuous_on_silence: restart raised %s", err))
		m.mu.Lock()
		m.active = false
		m.mu.Unlock()
		m.status("idle")
		m.resumeWake()
		return
	}
	m.status("listening")
}

// noteSpoken appends spoken text to the echo-cancellation buffer.
func (m *Mode) noteSpoken(text string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.spoken = append(m.spoken, []rune(text+" ")...)
	if extra := len(m.spoken) - spokenKeep; extra > 0 {
		m.spoken = append([]rune(nil), m.spoken[extra:]...)
	}
}

// Speaking reports whether speech audio is queued or playing.
func (m *Mode) Speaking() bool { return m.speaking() }

// speaking reports whether speech audio is queued or playing.
func (m *Mode) speaking() bool {
	m.mu.Lock()
	turn := m.turn
	m.mu.Unlock()
	return turn != nil && turn.pending() || m.player.sounding()
}

// Turn streams speech audio for a single agent response as text arrives.
type Turn struct {
	mode    *Mode
	profile string
	mu      sync.Mutex
	speaker *speaker
	// True once profile settings are loaded; text arriving beforehand is buffered in held
	opened bool
	held   []string
	ended  bool
	// True after speech has been canceled
	cut bool
}

// Reply starts streaming speech output for a response using profile, cutting off any active speech first.
func (m *Mode) Reply(ctx context.Context, profile string) *Turn {
	m.Cut()
	turn := &Turn{mode: m, profile: profile}
	m.mu.Lock()
	m.reply = turn
	m.mu.Unlock()
	go turn.open(context.WithoutCancel(ctx))
	return turn
}

// open loads the profile's voice settings, initializes speech synthesis, and starts thinking/barge-in monitors if configured.
func (t *Turn) open(ctx context.Context) {
	m := t.mode
	settings, err := m.backend.client.Voice(ctx, &speechv1.VoiceRequest{Profile: t.profile})
	if err != nil {
		log.Debug().Msgf("voice: could not read profile settings for reply; skipping TTS: %s", err)
	}
	mode, speaking := settings.GetMode(), settings.GetSpeaking()
	t.mu.Lock()
	t.opened = true
	held := t.held
	t.held = nil
	if t.cut || !mode.GetSpeak() || !speaking.GetReady() {
		t.mu.Unlock()
		return
	}
	t.speaker = newSpeaker(m, ctx, t.profile, int(speaking.GetLeast()), speaking.GetStreams())
	for _, text := range held {
		t.speaker.add(text)
	}
	ended := t.ended
	if ended {
		t.speaker.finish()
	}
	t.mu.Unlock()
	m.mu.Lock()
	current := m.reply == t
	if current {
		m.spoken, m.turn = nil, t.speaker
	}
	m.mu.Unlock()
	if !current {
		t.speaker.halt()
		return
	}
	if mode.GetThinkingSound() && !ended {
		m.player.think(func() bool { return !m.player.sounding() && !m.Recording() && !t.over() })
	}
	if mode.GetInput() && mode.GetBargeIn() {
		m.listen(ctx)
	}
}

// stop cancels speech output for this turn and clears any buffered text.
func (t *Turn) stop() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.cut, t.held = true, nil
	speaker := t.speaker
	t.mu.Unlock()
	if speaker != nil {
		speaker.halt()
	}
}

// over reports whether the turn has finished or been cut off.
func (t *Turn) over() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ended || t.cut
}

// Delta appends generated response text to the speech stream.
func (t *Turn) Delta(text string) {
	if t == nil || text == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case t.cut:
	case !t.opened:
		t.held = append(t.held, text)
	case t.speaker != nil:
		t.speaker.add(text)
	}
}

// Finish marks the response text complete, stops thinking tones, and flushes queued speech.
func (t *Turn) Finish() {
	if t == nil {
		return
	}
	t.mu.Lock()
	ended := t.ended
	t.ended = true
	speaker := t.speaker
	t.mu.Unlock()
	if ended {
		return
	}
	t.mode.player.quiet()
	if speaker != nil {
		speaker.finish()
	}
}

// live reports whether the turn is still generating or playing speech.
func (t *Turn) live() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return !t.ended || t.speaker != nil && t.speaker.pending()
}

// Spoken reports whether the turn is or may be spoken aloud.
func (t *Turn) Spoken() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return !t.cut && (!t.opened || t.speaker != nil)
}

// Cut stops queued and active speech, marking an interruption for the next message if audio was audible.
// Safe to call without blocking on audio devices; Stop, Record, StartWake, StopWake, ResumeWake, and Close may block.
func (m *Mode) Cut() {
	m.mu.Lock()
	turn := m.turn
	m.turn = nil
	reply := m.reply
	m.mu.Unlock()
	live := m.player.sounding() || turn != nil && turn.pending() && turn.audible()
	reply.stop()
	if turn != nil && turn.pending() {
		turn.halt()
	}
	if !live {
		return
	}
	m.player.Stop()
	m.mu.Lock()
	m.interrupted = true
	m.mu.Unlock()
}

// Hush silences active and queued speech without recording an interruption.
func (m *Mode) Hush() {
	m.mu.Lock()
	turn := m.turn
	m.turn = nil
	reply := m.reply
	m.mu.Unlock()
	reply.stop()
	if turn != nil && turn.pending() {
		turn.halt()
	}
	m.player.Stop()
}

// drop cuts active speech and clears the active turn so barge-in stops listening.
func (m *Mode) drop() {
	m.Cut()
	m.mu.Lock()
	m.reply = nil
	m.mu.Unlock()
}

// abortDuplex interrupts any active full-duplex barge-in recording and in-flight STT transcription.
func (m *Mode) abortDuplex() {
	m.mu.Lock()
	m.duplexOff = true
	stream := m.duplexStream
	cancel := m.duplexCancel
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if stream != nil {
		stream.Abort()
	}
}

// TakeInterrupted cuts any active speech and returns whether speech was interrupted since the last call.
func (m *Mode) TakeInterrupted() bool {
	m.Cut()
	m.mu.Lock()
	defer m.mu.Unlock()
	interrupted := m.interrupted
	m.interrupted = false
	return interrupted
}

// Off stops recording, silences speech, and stops thinking tones.
func (m *Mode) Off(ctx context.Context) {
	m.abortDuplex()
	m.Stop(ctx, false)
	m.drop()
	m.player.quiet()
}

// Close releases microphone and speaker resources.
func (m *Mode) Close() {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	m.Off(context.Background())
	m.duplexWG.Wait()
	m.mu.Lock()
	rec := m.rec
	m.rec = nil
	m.mu.Unlock()
	if rec != nil {
		rec.shutdown()
	}
	m.StopWake()
}
