package voice

import (
	"cmp"
	"context"
	"os"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
	"github.com/lotekrelay/icebath/v2/pkg/vad"
)

// Hear takes 16 kHz mono samples from a microphone of this computer, for voice mode here.
func (c *Conversation) Hear(samples []int16) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended {
		return
	}
	for _, frame := range c.framer.Push(samples) {
		c.frame(frame)
	}
}

// audioIn takes a piece of the client's audio. c.mu is held.
func (c *Conversation) audioIn(data []byte) {
	if c.normalizer == nil {
		if c.capturing {
			c.file = append(c.file, data...)
		}
		return
	}
	for _, frame := range c.framer.Push(c.normalizer.Push(data)) {
		c.frame(frame)
	}
}

// now returns the audio clock: when the newest frame was heard, counted in frames from the start of the conversation. c.mu is held.
func (c *Conversation) now() time.Time {
	return c.epoch.Add(time.Duration(c.clock) * vad.FrameMS * time.Millisecond)
}

// frame takes one 30 ms frame of audio and hands it to whatever listens now: the capture, the wake-word listener, or the barge-in
// detector during a reply. c.mu is held.
func (c *Conversation) frame(f []int16) {
	c.clock++
	c.ring.Add(f)
	switch {
	case c.ended || c.stage == speechv1.VoiceStage_VOICE_STAGE_PAUSED:
	case c.capturing:
		c.hearFrame(f)
	case c.stage == speechv1.VoiceStage_VOICE_STAGE_WAITING_WAKE:
		if c.holder != "" && c.wakeCapture == speechconfig.CaptureClient {
			c.host.Feed(c.holder, vad.Bytes(f))
		}
	case c.stage == speechv1.VoiceStage_VOICE_STAGE_THINKING || c.stage == speechv1.VoiceStage_VOICE_STAGE_SPEAKING:
		if c.bargeOn && c.detector != nil && c.muted != c.reply {
			if phase := c.detector.Feed(vad.RMS(f), c.playing()); phase != vad.NoPhase {
				c.bargeIn(phase, false, -1, -1)
			}
		}
	}
}

// hearFrame adds a frame to the capture and ends the capture where speech ends. c.mu is held.
func (c *Conversation) hearFrame(f []int16) {
	c.captured = append(c.captured, f...)
	if c.live != nil {
		c.live.Push(vad.Bytes(f))
	}
	if c.closer != nil {
		if c.closer.Feed(f) {
			c.endCapture("quiet after the interruption")
		}
		return
	}
	if c.start.GetClientVad() {
		return
	}
	switch c.endpointer.Feed(f, c.now()) {
	case vad.Confirmed:
		c.setStage(speechv1.VoiceStage_VOICE_STAGE_HEARING)
	case vad.Ended:
		c.endCapture(string(c.endpointer.Reason()))
	}
}

// listen starts a capture, from the frames heard just before when preroll is set. c.mu is held.
func (c *Conversation) listen(preroll bool) {
	if c.ended || c.capturing || c.stage == speechv1.VoiceStage_VOICE_STAGE_TRANSCRIBING {
		return
	}
	c.engaged = true
	c.capture++
	c.capturing = true
	c.heldUp = make(chan struct{})
	c.captured, c.file, c.closer, c.barged = nil, nil, nil, vad.NoPhase
	if preroll {
		for _, f := range c.ring.Items() {
			c.captured = append(c.captured, f...)
		}
	}
	c.endpointer = vad.NewEndpointer(c.limits, c.now())
	c.wakeWanted(false)
	if c.start.GetClientVad() {
		c.setStage(speechv1.VoiceStage_VOICE_STAGE_HEARING)
	} else {
		c.setStage(speechv1.VoiceStage_VOICE_STAGE_LISTENING)
	}
	c.openLive(c.capture, c.heldUp)
}

// openLive opens a live transcription of the capture when the recognizer streams, so partial words reach the client and the
// recognizer's own end of speech can end the capture. c.mu is held.
func (c *Conversation) openLive(capture int, done chan struct{}) {
	if c.normalizer == nil || !c.ready.GetLive() || c.recorded != nil {
		return
	}
	cfg := c.cfg
	go func() {
		job := c.speech.Job(cfg).For(c.life)
		live, _, err := job.Listen(c.life, func(text string) {
			c.mu.Lock()
			defer c.mu.Unlock()
			if capture == c.capture && c.capturing {
				c.emit(event(&speechv1.DuplexEvent_Partial{Partial: text}))
			}
		})
		if err != nil || live == nil {
			return
		}
		c.mu.Lock()
		if capture != c.capture || !c.capturing || c.ended {
			c.mu.Unlock()
			live.Cancel()
			return
		}
		c.live = live
		live.Push(vad.Bytes(c.captured))
		endpoint := c.recognizerEndpoint && c.closer == nil && !c.start.GetClientVad()
		c.mu.Unlock()
		ended, ok := live.(speech.Endpointed)
		if !ok || !endpoint {
			return
		}
		select {
		case <-ended.Ended():
			c.mu.Lock()
			if capture == c.capture && c.capturing {
				c.debug("the recognizer heard the end of speech")
				c.endCapture("recognizer endpoint")
			}
			c.mu.Unlock()
		case <-done:
		case <-c.life.Done():
		}
	}()
}

// dropCapture throws the capture in progress away. c.mu is held.
func (c *Conversation) dropCapture() {
	if !c.capturing {
		return
	}
	c.capturing = false
	c.capture++
	close(c.heldUp)
	c.captured, c.file, c.closer, c.barged = nil, nil, nil, vad.NoPhase
	if c.live != nil {
		c.live.Cancel()
		c.live = nil
	}
	if c.recorded != nil {
		go c.recorded()
	}
}

// heardAudio is a finished capture on its way to the recognizer.
type heardAudio struct {
	capture int
	samples []int16
	file    []byte
	format  string
	live    speech.Live
	barged  vad.Phase
	peak    int
	seconds float64
}

// endCapture ends the capture and transcribes it, or reports it discarded when it is too short or too quiet. c.mu is held.
func (c *Conversation) endCapture(reason string) {
	if !c.capturing {
		return
	}
	c.debug("capture ended (%s)", reason)
	c.capturing = false
	close(c.heldUp)
	heard := heardAudio{capture: c.capture, samples: c.captured, file: c.file, format: c.start.GetInput().GetContainer(), live: c.live,
		barged: c.barged}
	c.captured, c.file, c.live, c.barged = nil, nil, nil, vad.NoPhase
	keep := true
	switch {
	case c.normalizer == nil:
		keep = len(heard.file) > 0
	case c.recorded != nil:
	case c.closer == nil && !c.start.GetClientVad():
		keep = c.endpointer.Keep()
		heard.peak, heard.seconds = c.endpointer.Peak(), c.endpointer.Seconds()
	default:
		heard.seconds = float64(len(heard.samples)) / vad.Rate
		for start := 0; start < len(heard.samples); start += vad.Frame {
			heard.peak = max(heard.peak, int(vad.RMS(heard.samples[start:min(start+vad.Frame, len(heard.samples))])))
		}
		keep = heard.seconds >= c.limits.Shortest.Seconds() && float64(heard.peak) >= c.limits.Threshold
	}
	c.closer = nil
	if !keep {
		if heard.live != nil {
			heard.live.Cancel()
		}
		c.emit(event(&speechv1.DuplexEvent_Transcribed{Transcribed: &speechv1.Transcribed{Discarded: true, Peak: int32(heard.peak),
			Seconds: heard.seconds, Barge: heard.barged != vad.NoPhase}}))
		c.silence()
		return
	}
	c.setStage(speechv1.VoiceStage_VOICE_STAGE_TRANSCRIBING)
	go c.transcribe(heard, c.cfg)
}

// transcribe turns a finished capture into words, from the live transcription when it produced any and else from the recording, and
// hands them on.
func (c *Conversation) transcribe(heard heardAudio, cfg *config.Config) {
	ctx, refused := c.asking(c.life)
	job := c.speech.Job(cfg).For(ctx)
	if c.recorded != nil {
		heard.samples = c.recorded()
		heard.seconds = float64(len(heard.samples)) / vad.Rate
	}
	var t speech.Transcript
	fromLive := false
	if heard.live != nil {
		t = heard.live.Finish(speech.FinishTimeout)
		if t.Success && strings.TrimSpace(t.Text) != "" || t.Filtered {
			fromLive, t = true, job.Spoken(t)
		} else {
			log.Info().Msgf("Live speech to text returned no words (%s), transcribing the recording", cmp.Or(t.Error, "empty"))
		}
	}
	if !fromLive {
		t = c.recording(ctx, job, heard)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended || heard.capture != c.capture {
		return
	}
	if c.refuse(refused) {
		return
	}
	c.took(t, heard, fromLive)
}

// recording transcribes the captured audio as a file under the profile's scratch folder.
func (c *Conversation) recording(ctx context.Context, job *speech.Job, heard heardAudio) speech.Transcript {
	if heard.file != nil {
		file, err := os.CreateTemp(job.Scratch(), "icebath-voice-*."+strings.ToLower(strings.TrimPrefix(heard.format, ".")))
		if err != nil {
			return speech.Failure("Could not keep the recording to transcribe it: " + strs.Full(err.Error()))
		}
		_, err = file.Write(heard.file)
		if cerr := file.Close(); err == nil {
			err = cerr
		}
		defer os.Remove(file.Name())
		if err != nil {
			return speech.Failure("Could not keep the recording to transcribe it: " + strs.Full(err.Error()))
		}
		return job.Recording(ctx, file.Name())
	}
	if len(heard.samples) == 0 {
		return speech.Transcript{NoSpeech: true}
	}
	path, err := job.Recorded(vad.Bytes(heard.samples), vad.Rate)
	if err != nil {
		return speech.Failure("Could not keep the recording to transcribe it: " + strs.Full(err.Error()))
	}
	defer os.Remove(path)
	return job.Recording(ctx, path)
}

// took reports a transcript and acts on it: it drops silence, mishearings and the speaker's own echo, stops on a stop phrase, and
// sends anything else to the session. c.mu is held.
func (c *Conversation) took(t speech.Transcript, heard heardAudio, fromLive bool) {
	text := strings.TrimSpace(t.Text)
	report := &speechv1.Transcribed{Text: text, Provider: t.Provider, NoSpeech: t.NoSpeech, Filtered: t.Filtered,
		Error: Clean(c.cfg.Profile(), t.Error), Peak: int32(heard.peak), Seconds: heard.seconds, Segments: int32(t.Segments), Kind: t.Kind,
		Barge: heard.barged != vad.NoPhase, Live: fromLive}
	switch {
	case !t.Success || text == "" || t.Filtered:
		report.Text = ""
		c.emit(event(&speechv1.DuplexEvent_Transcribed{Transcribed: report}))
		c.silence()
		return
	case heard.barged == vad.Playback && c.echoes.Echo(text, c.echoSimilarity):
		c.debug("dropped what the microphone heard of the spoken reply")
		report.Text, report.Echo = "", true
		c.emit(event(&speechv1.DuplexEvent_Transcribed{Transcribed: report}))
		c.rest()
		return
	case speech.StopPhrase(speech.StopPhrases(c.cfg), text):
		report.StopPhrase = true
		c.emit(event(&speechv1.DuplexEvent_Transcribed{Transcribed: report}))
		c.stopPhrase(text)
		return
	}
	c.emit(event(&speechv1.DuplexEvent_Transcribed{Transcribed: report}))
	c.silent = 0
	c.submit(text)
}

// silence counts a recording in which nothing was said. Silent recordings in a row end voice mode at the limit, unless the session works
// or a reply plays meanwhile. A conversation the wake word starts waits for it again instead, and voice mode here keeps listening.
// c.mu is held.
func (c *Conversation) silence() {
	if !c.busy && !c.playing() {
		c.silent++
	} else {
		c.debug("silent recording not counted, the session works or a reply plays")
	}
	if c.silent < c.silentLimit {
		c.rest()
		return
	}
	c.silent = 0
	c.engaged = false
	if c.here && c.resting == speechv1.VoiceStage_VOICE_STAGE_LISTENING {
		c.rest()
		return
	}
	if wakes(c.start.GetTrigger()) || c.here {
		c.debug("%d silent recordings in a row, waiting again", c.silentLimit)
		c.rest()
		return
	}
	c.finish(speechv1.EndReason_END_REASON_SILENT, "", "")
}

// stopPhrase acts on a stop phrase: it hushes the reply and ends voice mode, or waits for the wake word again in a conversation the wake
// word starts. c.mu is held.
func (c *Conversation) stopPhrase(said string) {
	c.dropCapture()
	c.cut(c.phase(), true, -1, -1, true)
	c.engaged = false
	c.silent = 0
	if wakes(c.start.GetTrigger()) {
		c.debug("stop phrase %q, waiting for the wake word again", said)
		c.rest()
		return
	}
	c.finish(speechv1.EndReason_END_REASON_STOP_PHRASE, said, "")
}

// rest goes back to waiting for the next utterance: it listens again in a hands-free exchange or an always-listening conversation, waits
// for the wake word, or waits for a begin control. c.mu is held.
func (c *Conversation) rest() {
	if c.ended || c.capturing {
		return
	}
	switch {
	case c.continuous && c.engaged, c.resting == speechv1.VoiceStage_VOICE_STAGE_LISTENING:
		c.stage = speechv1.VoiceStage_VOICE_STAGE_UNSPECIFIED
		c.listen(false)
	case c.resting == speechv1.VoiceStage_VOICE_STAGE_WAITING_WAKE:
		c.setStage(speechv1.VoiceStage_VOICE_STAGE_WAITING_WAKE)
		c.wakeWanted(c.start.GetTrigger() == speechv1.Trigger_TRIGGER_WAKE_SERVER)
	default:
		c.setStage(speechv1.VoiceStage_VOICE_STAGE_IDLE)
	}
}

// submit sends what the user said to the session: a new one when the conversation has none or the wake word asked for one. It follows
// the session before sending, so no word of the reply is missed. c.mu is held.
func (c *Conversation) submit(text string) {
	c.setStage(speechv1.VoiceStage_VOICE_STAGE_THINKING)
	session := c.session
	if c.fresh {
		session = ""
	}
	said, heard := speech.Utterance{Text: text, Surface: c.surface, Interrupted: c.interrupted, Heard: c.heard}, c.heard
	c.interrupted, c.heard, c.fresh = false, "", false
	c.awaiting = true
	c.detector = vad.NewBarge(c.barging)
	cfg, caller, surface := c.cfg, c.caller, c.surface
	go func() {
		ctx, cancel := context.WithTimeout(caller, converseWait)
		defer cancel()
		fresh := session == ""
		if fresh {
			id, err := c.agent.Start(ctx, cfg, surface)
			if err != nil {
				c.failed(text, err)
				return
			}
			session = id
		}
		c.ensureFollow(session)
		if err := c.agent.Converse(ctx, session, said); err != nil {
			c.failed(text, err)
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.ended {
			return
		}
		c.session = session
		c.ready.SessionId = session
		if c.replying && c.muted == c.reply {
			// The reply the user cut in on may go on answering this message, which is read as a reply of its own.
			c.replying = false
		}
		c.emit(event(&speechv1.DuplexEvent_Submitted{Submitted: &speechv1.Submitted{SessionId: session, Text: text,
			Interrupted: said.Interrupted, NewSession: fresh, Heard: heard}}))
	}()
}

// failed tells the user that what they said did not reach the session, and listens again.
func (c *Conversation) failed(text string, err error) {
	log.Warn().Str("conversation", c.id).Err(err).Msg("Voice: could not send a message to its session")
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended {
		return
	}
	c.awaiting = false
	c.notice("Voice mode could not send “" + text + "”: " + strs.Full(Clean(c.cfg.Profile(), err.Error())))
	if c.stage == speechv1.VoiceStage_VOICE_STAGE_THINKING && !c.replying {
		c.rest()
	}
}
