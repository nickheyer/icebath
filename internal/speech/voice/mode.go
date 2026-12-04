// Voice input on the machine the app runs on: recordings from its microphone turned into text by the server, replies the server speaks played
// on its speakers, talking over a reply to cut it off, and the wake word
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
	speechv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1/speechv1connect"
)

// Silent recordings in a row that end voice mode
const silentLimit = 3

// Runes of spoken text kept to tell the speaker's own sound from a person talking over it
const spokenKeep = 3000

// What voice input tells the app, each called off the app's own goroutine
type Events struct {
	// listening, transcribing or idle
	Status func(state string)
	// Words heard so far of a recording a live transcription follows
	Partial func(text string)
	// What a recording said, to send or put in the prompt
	Transcript func(text string)
	// A stop phrase ended voice input
	Stopped func(text string)
	// Recordings came back silent three times, which ended voice input
	Silent func()
	// Talking over a reply that was still being written, which the app stops
	Interrupted func()
	// The wake phrase was heard: of the profile, which names the session it is for when the phrases of the profiles are told apart, and whether
	// Start a new session is on
	Woke func(phrase, profile string, routed, fresh bool)
	// Refused gets a refused program install, which turns voice off
	Refused func(program string)
}

// Voice input of the app
type Mode struct {
	speech  *speech.Speech
	backend *backend
	events  Events
	player  *player

	mu       sync.Mutex
	settings *speechv1.VoiceReply
	// Continuous recording: running, stopping while the last capture transcribes, rearmed after each transcript
	active   bool
	stopping bool
	restart  bool
	rec      recorder
	silent   int
	gen      int
	// Agent busy probe: a silent recording during a reply doesn't count
	busy func() bool
	// Reply being written, its speech, and the listener for talking over them
	reply  *Turn
	turn   *speaker
	duplex bool
	spoken []rune
	// Speech that sounded was cut, which the next message is told
	interrupted bool
	wake        *listener
}

// Voice input over the speech service, of the profile the app is on, and the speech host of this machine for what runs here; the
// recordings a capture that died left behind are removed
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

// SessionOf sets the function that names a voice action's session, which asks before a program installs.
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

// Settings of the profile the app is on, read again from the server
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

// Settings last read
func (m *Mode) Settings() *speechv1.VoiceReply {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.settings
}

// Whether the text alone is one of the stop phrases
func (m *Mode) StopPhrase(text string) bool {
	return speech.StopPhrase(m.mode().GetStopPhrases(), text)
}

// Probe of the agent working on a reply
func (m *Mode) Busy(probe func() bool) {
	m.mu.Lock()
	m.busy = probe
	m.mu.Unlock()
}

// Step of recording and recognition kept in the log while Debug is on, never written over the screen the app draws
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

// Opens the live transcription of a recording when the recognizer streams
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

// Whether a recording runs
func (m *Mode) Recording() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active
}

// Whether a recording that stopped is still being transcribed
func (m *Mode) Transcribing() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stopping
}

// Starts recording until the speaker falls silent, the transcript sent to the app. Rearmed after each one when restart is set. False while
// the last recording still transcribes
func (m *Mode) Record(ctx context.Context, restart bool) (bool, error) {
	m.mu.Lock()
	if m.active {
		m.mu.Unlock()
		m.debug("start_continuous: already active, nothing to do")
		return true, nil
	}
	if m.stopping {
		m.mu.Unlock()
		m.debug("start_continuous: busy, as a stop or transcription is in progress")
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
	// A recording starts over speech still playing, and the listener for talking over the reply gives up the microphone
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

// Ends recording, the recording made so far transcribed when asked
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
		// The microphone is free again while the recording transcribes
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

// Clears the stopping mark, plays the stopped cue and hands the microphone back to the wake word
func (m *Mode) stopped() {
	m.mu.Lock()
	m.stopping = false
	m.mu.Unlock()
	m.beep(660, 2)
	m.status("idle")
	m.resumeWake()
}

// Whether a silent recording doesn't count: speech playing or the agent working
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

// Counts a silent recording, the lock held: whether it reached the limit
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

// Tells the app voice mode ended: by a stop phrase, otherwise by silence
func (m *Mode) halt(stop bool, said string) {
	switch {
	case stop && m.events.Stopped != nil:
		call(func() { m.events.Stopped(said) })
	case m.events.Silent != nil:
		call(m.events.Silent)
	}
}

// Where a recording ended, how its transcription failing is logged, what a stop phrase does and whether the transcript is traced
type ending struct {
	where, failed, halts string
	trace                bool
}

var (
	heardStop    = ending{where: "stop_continuous", failed: "failed to stop/transcribe recorder: %s", halts: "ending voice mode"}
	heardSilence = ending{where: "_continuous_on_silence", failed: "continuous transcription failed: %s", halts: "ending loop", trace: true}
)

// Transcript of a finished recording, whether it was only a stop phrase, and that phrase. The file removed. A live transcription that heard
// nothing gives way to transcribing the file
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
	if !t.Success || text == "" || speech.Hallucination(text) && !m.StopPhrase(text) {
		return "", false, ""
	}
	if m.StopPhrase(text) {
		m.debug(fmt.Sprintf("%s: stop phrase %q, %s", e.where, text, e.halts))
		return "", true, text
	}
	return text, false, ""
}

// The recorder fell silent: the recording transcribed and sent, then recording rearmed or ended
func (m *Mode) silenced(ctx context.Context) {
	m.debug("_continuous_on_silence: fired")
	m.mu.Lock()
	if !m.active {
		m.mu.Unlock()
		m.debug("_continuous_on_silence: the loop is inactive, so it stops")
		return
	}
	rec := m.rec
	m.mu.Unlock()
	if rec == nil {
		m.debug("_continuous_on_silence: there is no recorder, so it stops")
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
		m.debug("_continuous_on_silence: stopped during the transcription, so it does not start again")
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

// Waits out speech that plays, then records again, or ends a one shot recording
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

// Adds text handed to speech to what the reply said aloud
func (m *Mode) noteSpoken(text string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.spoken = append(m.spoken, []rune(text+" ")...)
	if extra := len(m.spoken) - spokenKeep; extra > 0 {
		m.spoken = append([]rune(nil), m.spoken[extra:]...)
	}
}

// Whether speech of a reply is still to say or sounding
func (m *Mode) Speaking() bool { return m.speaking() }

// Whether speech is still to say or sounding
func (m *Mode) speaking() bool {
	m.mu.Lock()
	turn := m.turn
	m.mu.Unlock()
	return turn != nil && turn.pending() || m.player.sounding()
}

// Speech of one reply as it is written, which the app feeds and ends. Its words wait while the settings of its profile are read
type Turn struct {
	mode    *Mode
	profile string
	mu      sync.Mutex
	speaker *speaker
	// The settings were read, and the words that came before
	opened bool
	held   []string
	ended  bool
	// Its speech was cut, so none of it is read any more
	cut bool
}

// Opens the speech of a reply now being written in a session on the profile, as the profile's own settings say, read as the reply starts:
// its words read aloud as they arrive while Speak replies is on and a voice can read them, whether the message was typed or spoken and
// whether voice input is on or off. The thinking sound meanwhile, which belongs to reading a reply aloud. And talking over it heard while
// voice input is on with Interrupt by talking. Speech that sounds is cut first
func (m *Mode) Reply(ctx context.Context, profile string) *Turn {
	m.Cut()
	turn := &Turn{mode: m, profile: profile}
	m.mu.Lock()
	m.reply = turn
	m.mu.Unlock()
	go turn.open(context.WithoutCancel(ctx))
	return turn
}

// Reads the settings of the reply's profile and starts what they ask for, the words that came meanwhile handed on
func (t *Turn) open(ctx context.Context) {
	m := t.mode
	settings, err := m.backend.client.Voice(ctx, &speechv1.VoiceRequest{Profile: t.profile})
	if err != nil {
		log.Debug().Msgf("voice: the reply's profile settings could not be read, so it is not read aloud: %s", err)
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

// Cuts the speech of the reply for good: nothing more of it is read, and its speech, when it has started, stops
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

// Whether the reply's text ended or its speech was cut
func (t *Turn) over() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ended || t.cut
}

// Adds reply text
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

// The reply text ended: the blips stop, what is queued is still said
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

// Whether the reply is still written or said
func (t *Turn) live() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return !t.ended || t.speaker != nil && t.speaker.pending()
}

// Whether the reply is read aloud, or its settings are still read to tell
func (t *Turn) Spoken() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return !t.cut && (!t.opened || t.speaker != nil)
}

// Cuts the speech of the reply: what is queued dropped, what sounds silenced and nothing more of it read, speech that sounded or waited
// to latched for the next message. The thinking blips go on until the reply ends. Nothing in it waits on the sound system, so it runs on
// the loop that draws an app, as Hush, Speaking and TakeInterrupted do; Stop, Record, StartWake, StopWake, ResumeWake and Close wait
// on devices and run elsewhere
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

// Silences the speech of the reply, what sounds and what is still to come of it, with the next message not told of it: for Speak replies
// turned off, the stop key, or the session of the reply closing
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

// Cuts the speech and lets go of the reply, so nothing listens for talking over it any more
func (m *Mode) drop() {
	m.Cut()
	m.mu.Lock()
	m.reply = nil
	m.mu.Unlock()
}

// Whether the next message cuts a spoken reply off or follows one that was, the latch cleared. The speech of the reply before cut first,
// what plays and what was still to come of it
func (m *Mode) TakeInterrupted() bool {
	m.Cut()
	m.mu.Lock()
	defer m.mu.Unlock()
	interrupted := m.interrupted
	m.interrupted = false
	return interrupted
}

// Recording stopped, speech cut, listening for talking over the reply ended, the blips silenced
func (m *Mode) Off(ctx context.Context) {
	m.Stop(ctx, false)
	m.drop()
	m.player.quiet()
}

// Frees the microphone and speakers
func (m *Mode) Close() {
	m.Off(context.Background())
	m.mu.Lock()
	rec := m.rec
	m.rec = nil
	m.mu.Unlock()
	if rec != nil {
		rec.shutdown()
	}
	m.StopWake()
}
