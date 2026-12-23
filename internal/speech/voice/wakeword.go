package voice

import (
	"cmp"

	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	surfaces "github.com/lotekrelay/icebath/v2/internal/surface"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// arm takes the wake-word listener of this computer for the conversation: on the client's own stream, on the microphone voice mode
// here records from, or on the microphone of this computer, as wake_word.capture says.
func (c *Conversation) arm() error {
	c.mu.Lock()
	cfg, surface, session, direct := c.cfg, c.surface, c.session, c.direct
	c.mu.Unlock()
	settings := Settings(c.life, c.speech, c.profiles, cfg, direct)
	w := settings.GetWake()
	feed, place := c.here || captureFor(w, true) == speechconfig.CaptureClient, surface
	if c.here {
		place = speechconfig.HerePlace
	}
	armed, err := c.host.Arm(c.life, Arm{Settings: settings, Surface: place, Client: true, Session: session, Feed: feed, Source: c.source})
	if err != nil {
		return &Refusal{Text: strs.Full(Clean(cfg.Profile(), err.Error()))}
	}
	if !armed.Started {
		return &Refusal{Text: wakeRefusal(armed, w)}
	}
	c.mu.Lock()
	c.holder, c.watch, c.phrase, c.engine = armed.Holder, armed.Watch, armed.Phrase, armed.Engine
	c.wakeCapture = armed.Capture
	c.mu.Unlock()
	go c.hearWake(armed.Watch, armed.Holder)
	return nil
}

// wakeRefusal says why the wake-word listener did not start.
func wakeRefusal(armed Armed, w *speechv1.Wake) string {
	switch armed.Reason {
	case WakeDisabled:
		return "The wake word is off. Turn it on with /wake on."
	case WakeElsewhere:
		place := w.GetSurface()
		if place == speechconfig.HerePlace {
			place = "voice mode on the computer running icebath"
		} else {
			place = surfaces.Said(surfaces.Kind(place))
		}
		return "The wake word listens only for " + cmp.Or(place, w.GetSurface()) + ", as wake_word.surface says."
	case WakeOwned:
		if armed.Hint != "" {
			return armed.Hint
		}
		return "Another client already listens for the wake word on this computer."
	}
	return cmp.Or(armed.Hint, "The wake word cannot listen on this computer.")
}

// hearWake carries the listener's detections into the conversation until the listener or the conversation ends, and pauses and
// resumes the listener as the conversation asks.
func (c *Conversation) hearWake(watch *Watch, holder string) {
	for {
		select {
		case woke := <-watch.Woken():
			c.mu.Lock()
			c.woke(woke)
			c.mu.Unlock()
		case <-c.wakeKick:
			c.mu.Lock()
			on, current := c.wakeOn, c.holder == holder && !c.ended
			c.mu.Unlock()
			switch {
			case !current:
			case on:
				c.host.Resume(holder)
			default:
				c.host.Pause(holder)
			}
		case <-watch.Done():
			c.mu.Lock()
			if c.holder == holder {
				c.holder, c.watch = "", nil
				if watch.Reason() == EndFailed && !c.ended {
					c.finish(speechv1.EndReason_END_REASON_FAILED, "", "The wake word listener stopped because its microphone could not "+
						"recover. Check the microphone, then start voice mode again.")
				}
			}
			c.mu.Unlock()
			return
		case <-c.life.Done():
			return
		}
	}
}

// wakeWanted asks the listener to hear or to pause. c.mu is held.
func (c *Conversation) wakeWanted(on bool) {
	if c.holder == "" || c.wakeOn == on {
		return
	}
	c.wakeOn = on
	signal(c.wakeKick)
}

// pauseWake pauses the listener while the conversation listens without it. c.mu is held.
func (c *Conversation) pauseWake() {
	c.wakeWanted(false)
}

// disarm gives the wake-word listener back. c.mu is held.
func (c *Conversation) disarm() {
	if c.holder == "" {
		return
	}
	holder := c.holder
	c.holder, c.watch, c.wakeOn = "", nil, false
	go c.host.Disarm(holder)
}

// woke starts listening after the listener heard the wake phrase. c.mu is held.
func (c *Conversation) woke(w Woke) {
	// The listener pauses itself on a detection.
	c.wakeOn = false
	if c.ended || c.stage != speechv1.VoiceStage_VOICE_STAGE_WAITING_WAKE {
		return
	}
	fresh := w.Fresh
	switch {
	case c.here && c.sessions == SessionsNew:
		fresh = true
	case c.here && c.sessions == SessionsKeep:
		fresh = false
	case !c.here && c.start.Fresh != nil:
		fresh = c.start.GetFresh()
	}
	c.wakened(w.Phrase, w.Profile, fresh, false)
	c.listen(false)
}

// clientWoke applies a detection of the client's own wake-word detector: it starts listening, or cuts the reply it speaks over.
// c.mu is held.
func (c *Conversation) clientWoke(w *speechv1.ClientWoke) {
	fresh := c.cfg.GetBool(speechconfig.WakeNewSession)
	if c.start.Fresh != nil {
		fresh = c.start.GetFresh()
	}
	switch c.stage {
	case speechv1.VoiceStage_VOICE_STAGE_THINKING, speechv1.VoiceStage_VOICE_STAGE_SPEAKING:
		c.wakened(w.GetPhrase(), w.GetProfile(), fresh, true)
		c.bargeIn(c.phase(), true, -1, -1)
	case speechv1.VoiceStage_VOICE_STAGE_WAITING_WAKE, speechv1.VoiceStage_VOICE_STAGE_IDLE, speechv1.VoiceStage_VOICE_STAGE_LISTENING:
		c.wakened(w.GetPhrase(), w.GetProfile(), fresh, true)
		c.listen(false)
	}
}

// wakened reports a wake phrase and moves to the profile it named, whose words go to a new session. c.mu is held.
func (c *Conversation) wakened(phrase, named string, fresh, byClient bool) {
	if named != "" && named != c.cfg.Profile() {
		if cfg, err := c.speech.Profile(named); err == nil {
			c.cfg, c.session, fresh = cfg, "", true
			c.ready.Profile, c.ready.SessionId = cfg.Profile(), ""
		}
	}
	c.fresh = fresh
	c.debug("wake phrase %q heard (profile %s, new session %t)", phrase, c.cfg.Profile(), fresh)
	c.emit(event(&speechv1.DuplexEvent_Woke{Woke: &speechv1.WakeHeard{Phrase: cmp.Or(phrase, c.phrase), Profile: named, NewSession: fresh,
		ByClient: byClient}}))
}
