package voice

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/audio"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/lotekrelay/icebath/v2/pkg/vad"
)

// Reply audio limits.
const (
	// audioPiece is the largest audio chunk one event carries, below the message size limit of a stream
	audioPiece = 256 << 10
	// ackGrace is how long the server waits past its own reckoning for a client that reports playback before it counts the reply as played
	ackGrace = 5 * time.Second
)

// follow starts following session in the background. c.mu is held.
func (c *Conversation) follow(session string) {
	go c.ensureFollow(session)
}

// ensureFollow follows session's replies, replacing a follow of another session, and returns once the follow is in place, so a
// message sent after it is never answered unheard.
func (c *Conversation) ensureFollow(session string) {
	c.mu.Lock()
	if c.ended || c.following != nil && c.followed == session {
		c.mu.Unlock()
		return
	}
	if c.following != nil {
		c.following()
	}
	c.follows++
	followed := c.follows
	ctx, cancel := context.WithCancel(c.life)
	c.following, c.followed = cancel, session
	c.mu.Unlock()
	replies, err := c.agent.Follow(ctx, session)
	if err != nil || replies == nil {
		if err != nil {
			log.Warn().Str("conversation", c.id).Str("session", session).Err(err).Msg("Voice: could not follow the session")
		}
		c.mu.Lock()
		if c.follows == followed {
			c.following, c.followed = nil, ""
		}
		c.mu.Unlock()
		cancel()
		return
	}
	go func() {
		for reply := range replies {
			c.mu.Lock()
			if c.ended || c.follows != followed {
				c.mu.Unlock()
				cancel()
				return
			}
			c.replyEvent(reply)
			c.mu.Unlock()
		}
		c.mu.Lock()
		if c.follows == followed {
			c.following, c.followed = nil, ""
		}
		c.mu.Unlock()
		cancel()
	}()
}

// reads reports whether the conversation reads the reply under way: one it asked for, or with the all scope any reply while the user
// is not talking. c.mu is held.
func (c *Conversation) reads() bool {
	if c.muted == c.reply && c.replying {
		return false
	}
	if c.awaiting || c.replying {
		return true
	}
	return c.scope == speechconfig.ScopeAll && !(c.capturing && c.stage != speechv1.VoiceStage_VOICE_STAGE_LISTENING)
}

// replyEvent applies one event of the followed session. c.mu is held.
func (c *Conversation) replyEvent(r speech.Reply) {
	switch {
	case r.Continued != "":
		c.session = r.Continued
		c.ready.SessionId = r.Continued
		c.follow(r.Continued)
	case r.Busy:
		c.busy = true
		if c.awaiting {
			c.beginReply()
		}
	case r.Turn:
		if c.reads() {
			c.beginReply()
		}
	case r.Restart:
		if c.replying && c.muted != c.reply {
			c.emit(event(&speechv1.DuplexEvent_Reply{Reply: &speechv1.ReplyText{Reply: int32(c.reply), Restart: true}}))
			if c.reading != nil {
				c.reading.Restart()
			}
			c.text.Reset()
			c.hold.Reset()
			c.scrubbed, c.said, c.fed = "", 0, false
		}
		if r.Delta != "" {
			c.delta(r.Delta)
		}
	case r.Delta != "":
		c.delta(r.Delta)
	case r.Message != "":
		if c.reads() {
			c.beginReply()
			if c.reading != nil && c.muted != c.reply {
				c.completeMessage(r.Message)
			}
		}
	case r.Idle:
		c.busy = false
		c.endReply()
	}
}

// delta takes new text of the reply. c.mu is held.
func (c *Conversation) delta(text string) {
	if !c.reads() {
		return
	}
	c.beginReply()
	c.emit(event(&speechv1.DuplexEvent_Reply{Reply: &speechv1.ReplyText{Reply: int32(c.reply), Delta: text}}))
	if c.reading == nil {
		return
	}
	if safe := c.hold.Feed(text); safe != "" {
		c.text.WriteString(safe)
		c.settled(false)
	}
}

// beginReply starts a reply: the stage moves to thinking, the barge-in detector starts measuring the room, and a reading starts when
// replies are read aloud. c.mu is held.
func (c *Conversation) beginReply() {
	if c.replying {
		return
	}
	c.replying, c.replyDone = true, false
	c.reply++
	if c.capturing && c.stage == speechv1.VoiceStage_VOICE_STAGE_LISTENING && !c.awaiting {
		// A reply nobody here asked for is read once the user is not talking, so the capture that heard nothing yet is dropped.
		c.dropCapture()
	}
	if c.detector == nil {
		c.detector = vad.NewBarge(c.barging)
	}
	if !c.capturing {
		c.setStage(speechv1.VoiceStage_VOICE_STAGE_THINKING)
	}
	c.text.Reset()
	c.hold.Reset()
	c.scrubbed, c.said, c.fed = "", 0, false
	if !c.speak {
		return
	}
	v := &voicing{c: c, reply: c.reply, base: c.next, rate: int(c.pcmOut.GetSampleRate()), channels: int(max(1, c.pcmOut.GetChannels())),
		encoding: encodingOf(c.pcmOut.GetEncoding())}
	job := c.speech.Job(c.cfg).For(c.life)
	c.voicing = v
	c.reading = job.Read(c.life, v)
	v.job = job
	reading := c.reading
	go func() {
		<-reading.Done()
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.reading == reading {
			c.reading, c.voicing = nil, nil
			c.checkSettled()
		}
	}()
}

// settled reads aloud the part of the reply that is masked and final, without repeating words already read. done takes the rest.
// c.mu is held.
func (c *Conversation) settled(done bool) {
	written := c.text.String()
	text, end := terminal.ChatSettled(c.cfg, written, c.scrubbed, done)
	c.text.Reset()
	c.text.WriteString(text)
	c.scrubbed = text[:end]
	from := 0
	for from < c.said && from < end && written[from] == text[from] {
		from++
	}
	if from < c.said {
		from = strings.LastIndexAny(text[:from], " \t\r\n") + 1
	}
	if end > from {
		c.reading.Feed(text[from:end])
		c.fed = true
	}
	c.said = end
}

// completeMessage reads out the rest of a message that is complete, or the whole of it when no part of it came as deltas. c.mu is held.
func (c *Conversation) completeMessage(message string) {
	if c.fed {
		c.text.WriteString(c.hold.Finish())
		c.settled(true)
	} else {
		c.reading.Feed(terminal.RedactChat(c.cfg, message))
	}
	c.reading.Flush()
	c.text.Reset()
	c.hold.Reset()
	c.scrubbed, c.said, c.fed = "", 0, false
}

// endReply closes the reply once the session stopped working: the reading finishes the sentences it holds, and the conversation
// listens again once they played. c.mu is held.
func (c *Conversation) endReply() {
	c.awaiting = false
	if !c.replying {
		return
	}
	c.emit(event(&speechv1.DuplexEvent_Reply{Reply: &speechv1.ReplyText{Reply: int32(c.reply), Done: true}}))
	c.replyDone = true
	if c.reading != nil && c.muted != c.reply {
		if c.fed {
			c.text.WriteString(c.hold.Finish())
			c.settled(true)
		}
		c.reading.Close(false)
		return
	}
	c.checkSettled()
}

// stopReading stops reading the reply aloud: at once and dropping the audio not sent yet when cut, else after what it holds. c.mu is
// held.
func (c *Conversation) stopReading(cut bool) {
	if c.reading == nil {
		return
	}
	c.reading.Close(cut)
	if cut {
		c.reading, c.voicing = nil, nil
		c.owner.dropAudio()
	}
}

// checkSettled moves on once a reply finished: every sentence was sent and played, as the client reported or as the server reckons
// it. c.mu is held.
func (c *Conversation) checkSettled() {
	if !c.replyDone || c.reading != nil || c.ended {
		return
	}
	if c.settle != nil {
		c.settle.Stop()
		c.settle = nil
	}
	if c.playing() {
		wait := max(time.Until(c.playEnd), 50*time.Millisecond)
		if c.acked {
			wait += ackGrace
		}
		c.settle = time.AfterFunc(wait, func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.settle = nil
			if c.replyDone && c.reading == nil && !c.ended {
				if c.playing() && !c.acked {
					c.checkSettled()
					return
				}
				c.afterReply()
			}
		})
		return
	}
	c.afterReply()
}

// afterReply goes back to listening once the reply played. c.mu is held.
func (c *Conversation) afterReply() {
	c.replying, c.replyDone = false, false
	c.detector = nil
	clear(c.sentences)
	if c.capturing || c.ended {
		return
	}
	c.debug("reply played")
	reply := c.reply
	time.AfterFunc(rearmAfter, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.ended || c.capturing || c.replying || c.reply != reply {
			return
		}
		c.rest()
	})
}

// playing reports whether reply audio still plays: a sentence the client has not reported done, or one the server reckons still
// plays, or sound of the client's own. c.mu is held.
func (c *Conversation) playing() bool {
	if c.clientPlay {
		return true
	}
	now := time.Now()
	for _, s := range c.sentences {
		switch {
		case s.done:
		case c.acked && (s.length > 0 || s.complete):
			return true
		case !c.acked && !s.begin.IsZero() && (!s.complete || now.Before(s.finish)):
			return true
		}
	}
	return false
}

// phase returns when a cut happens now: during playback while audio plays, else while the reply is written. c.mu is held.
func (c *Conversation) phase() vad.Phase {
	if c.playing() {
		return vad.Playback
	}
	return vad.Generation
}

// bargeIn cuts the reply the user talks over and captures what they say, from the audio heard just before. c.mu is held.
func (c *Conversation) bargeIn(phase vad.Phase, byClient bool, sentence int, playedMS int64) {
	c.debug("the user talked over the reply (%s)", phase)
	c.cut(phase, byClient, sentence, playedMS, false)
	c.listen(true)
	if c.capturing {
		c.closer = vad.NewClosing(c.limits.Threshold, c.closing, c.captureLimit)
		c.barged = phase
	}
}

// cut stops reading the reply aloud and reports what the user heard of it. A cut that is not a hush marks the next message as said
// over the reply. c.mu is held.
func (c *Conversation) cut(phase vad.Phase, byClient bool, sentence int, playedMS int64, hushed bool) {
	if !c.replying || c.muted == c.reply {
		return
	}
	heard, current, played := c.heardSoFar(sentence, playedMS)
	c.stopReading(true)
	c.muted = c.reply
	cutPhase := speechv1.CutPhase_CUT_PHASE_GENERATION
	if phase == vad.Playback {
		cutPhase = speechv1.CutPhase_CUT_PHASE_PLAYBACK
	}
	c.emit(event(&speechv1.DuplexEvent_Cut{Cut: &speechv1.Cut{Phase: cutPhase, Sentence: int32(current), Heard: heard,
		PlayedMs: played.Milliseconds(), ByClient: byClient, Hushed: hushed}}))
	if !hushed {
		c.interrupted, c.heard = true, heard
	}
	clear(c.sentences)
	c.clientPlay = false
	c.replyDone = !c.busy
	if c.replyDone {
		c.replying = false
	}
}

// heardSoFar returns the words of the reply the user heard, the sentence that played and how much of it played. sentence and playedMS
// are the client's report, or -1 when the server works them out: from the playback reports of a client that sends them, where only a
// sentence reported done counts whole and only the reported part of the one that plays counts, and else from its own reckoning of when
// each sentence plays. c.mu is held.
func (c *Conversation) heardSoFar(sentence int, playedMS int64) (string, int, time.Duration) {
	indexes := make([]int, 0, len(c.sentences))
	for index := range c.sentences {
		indexes = append(indexes, index)
	}
	slices.Sort(indexes)
	now := time.Now()
	var words []string
	current, played := -1, time.Duration(0)
	for _, index := range indexes {
		s := c.sentences[index]
		switch {
		case sentence >= 0 && index < sentence,
			sentence < 0 && (s.done || !c.acked && !s.begin.IsZero() && s.complete && !now.Before(s.finish)):
			words = append(words, s.text)
			continue
		case sentence >= 0 && index == sentence:
			played = time.Duration(max(0, playedMS)) * time.Millisecond
		case sentence < 0 && s.played > 0:
			played = s.played
		case sentence < 0 && !c.acked && !s.begin.IsZero() && now.After(s.begin):
			played = now.Sub(s.begin)
		default:
			continue
		}
		current = index
		length := s.length
		if length <= 0 {
			length = time.Duration(max(1, s.words)) * wordTime
		}
		said := strings.Fields(s.text)
		if part := min(len(said), int(float64(len(said))*played.Seconds()/length.Seconds())); part > 0 {
			words = append(words, strings.Join(said[:part], " "))
		}
		break
	}
	return strings.Join(words, " "), current, played
}

// interrupt applies the client's report that the user talked over the reply. c.mu is held.
func (c *Conversation) interrupt(i *speechv1.Interrupt) {
	if c.stage != speechv1.VoiceStage_VOICE_STAGE_THINKING && c.stage != speechv1.VoiceStage_VOICE_STAGE_SPEAKING {
		return
	}
	c.bargeIn(vad.Playback, true, int(i.GetSentence()), i.GetPlayedMs())
}

// playedReport applies how far the client played a sentence. c.mu is held.
func (c *Conversation) playedReport(p *speechv1.Played) {
	c.acked = true
	s := c.sentences[int(p.GetSentence())]
	if s == nil {
		return
	}
	s.played = time.Duration(p.GetMs()) * time.Millisecond
	if p.GetDone() {
		s.done = true
		c.checkSettled()
	}
}

// voicing passes the sentences of a reading and their audio to the conversation's streams, converted to what the client plays.
type voicing struct {
	c        *Conversation
	job      *speech.Job
	reply    int
	base     int
	offset   int
	rate     int
	channels int
	encoding audio.Encoding
	// The current sentence and clip: a converter for PCM, or the bytes of a file to pass on or to decode
	current *sentence
	convert *audio.Converter
	pcmRate int
	format  *speechv1.AudioFormat
	decode  string
	file    []byte
	first   bool
}

// live reports whether v still reads for the conversation, and holds c.mu when it does.
func (v *voicing) live() bool {
	v.c.mu.Lock()
	if v.c.voicing != v || v.c.ended {
		v.c.mu.Unlock()
		return false
	}
	return true
}

func (v *voicing) Sentence(index int, text string) error {
	if !v.live() {
		return context.Canceled
	}
	defer v.c.mu.Unlock()
	c := v.c
	s := &sentence{index: v.base + index, text: text, words: len(strings.Fields(text))}
	c.sentences[s.index] = s
	c.next = max(c.next, s.index+1)
	v.current, v.convert, v.format, v.decode, v.file = s, nil, nil, "", nil
	c.echoes.Note(text)
	c.emit(event(&speechv1.DuplexEvent_Sentence{Sentence: &speechv1.ReplySentence{Index: int32(s.index), Text: text, Reply: int32(v.reply),
		Offset: int32(v.offset)}}))
	v.offset += utf8.RuneCountInString(text) + 1
	return nil
}

func (v *voicing) Clip(format string, rate int) error {
	if err := v.flush(); err != nil {
		return err
	}
	if !v.live() {
		return context.Canceled
	}
	defer v.c.mu.Unlock()
	format = strings.ToLower(format)
	v.first, v.decode, v.file = true, "", nil
	if format == "pcm" {
		v.start(rate)
		return nil
	}
	if v.c.fileOK && (len(v.c.containers) == 0 || slices.Contains(v.c.containers, format)) {
		v.convert, v.format = nil, &speechv1.AudioFormat{Encoding: speechv1.Encoding_ENCODING_FILE, Container: format}
		return nil
	}
	v.decode = format
	return nil
}

// start makes the converter of a PCM clip at rate into the client's PCM format. c.mu is held.
func (v *voicing) start(rate int) {
	out := v.rate
	if out <= 0 {
		out = rate
	}
	v.convert = audio.NewConverter(rate, v.encoding, out, v.channels)
	v.format = &speechv1.AudioFormat{Encoding: v.c.pcmOut.GetEncoding(), SampleRate: int32(out), Channels: int32(v.channels)}
	if v.format.Encoding == speechv1.Encoding_ENCODING_UNSPECIFIED {
		v.format.Encoding = speechv1.Encoding_ENCODING_PCM_S16LE
	}
	v.pcmRate = rate
}

func (v *voicing) Data(data []byte) error {
	if !v.live() {
		return context.Canceled
	}
	if v.decode != "" {
		v.file = append(v.file, data...)
		v.c.mu.Unlock()
		return nil
	}
	var out []byte
	if v.convert != nil {
		out = v.convert.Push(data)
		v.played(time.Duration(len(data)/2) * time.Second / time.Duration(max(1, v.pcmRate)))
	} else {
		out = data
		v.played(0)
	}
	v.c.mu.Unlock()
	return v.send(out, false)
}

// later returns whichever of a and b comes last.
func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// played counts audio of length as sent for the current sentence and moves the stage to speaking. c.mu is held.
func (v *voicing) played(length time.Duration) {
	c, s := v.c, v.current
	if s == nil {
		return
	}
	if s.begin.IsZero() {
		s.begin = later(time.Now(), c.playEnd)
		if !c.capturing {
			c.setStage(speechv1.VoiceStage_VOICE_STAGE_SPEAKING)
		}
	}
	s.length += length
}

func (v *voicing) Said(index int) error {
	if err := v.flush(); err != nil {
		return err
	}
	if !v.live() {
		return context.Canceled
	}
	c, s := v.c, v.current
	if s != nil {
		s.complete = true
		if s.length <= 0 {
			s.length = time.Duration(max(1, s.words)) * wordTime
		}
		if s.begin.IsZero() {
			s.begin = later(time.Now(), c.playEnd)
		}
		s.finish = s.begin.Add(s.length)
		c.playEnd = s.finish
	}
	c.mu.Unlock()
	return v.send(nil, true)
}

// flush decodes a file clip the client cannot play into PCM and sends it.
func (v *voicing) flush() error {
	if v.decode == "" || len(v.file) == 0 {
		return nil
	}
	format, data := v.decode, v.file
	v.decode, v.file = "", nil
	rate := v.rate
	if rate <= 0 {
		rate = fileRate
	}
	pcm, err := v.job.PCM(v.c.life, data, format, rate)
	if err != nil {
		log.Warn().Str("conversation", v.c.id).Err(err).Msg("Voice: could not decode speech for the client")
		if v.live() {
			v.c.notice(strings.TrimSpace(err.Error()))
			v.c.mu.Unlock()
		}
		return nil
	}
	if !v.live() {
		return context.Canceled
	}
	v.start(rate)
	v.first = true
	out := v.convert.Push(pcm)
	v.played(time.Duration(len(pcm)/2) * time.Second / time.Duration(rate))
	v.c.mu.Unlock()
	return v.send(out, false)
}

// send passes audio of the current sentence to the owner, waiting while the owner's stream holds too much, and to every watcher. last
// marks the end of the sentence.
func (v *voicing) send(data []byte, last bool) error {
	for {
		piece := data[:min(len(data), audioPiece)]
		data = data[len(piece):]
		if len(piece) == 0 && !last {
			return nil
		}
		if !v.live() {
			return context.Canceled
		}
		c := v.c
		message := &speechv1.ReplyAudio{Sentence: int32(v.current.index), Data: piece, Last: last && len(data) == 0}
		if v.first && len(piece) > 0 {
			message.Format, v.first = v.format, false
		}
		ev := event(&speechv1.DuplexEvent_Audio{Audio: message})
		owner := c.owner
		watchers := make([]*outbox, 0, len(c.watched))
		for box := range c.watched {
			watchers = append(watchers, box)
		}
		c.mu.Unlock()
		for _, box := range watchers {
			box.audio(c.life, ev)
		}
		if err := owner.audio(c.life, ev); err != nil {
			if errors.Is(err, errStalled) {
				c.mu.Lock()
				c.notice(errStalled.Error())
				c.mu.Unlock()
			}
			return err
		}
		if len(data) == 0 {
			return nil
		}
	}
}
