package vad

import (
	"time"

	"github.com/rs/zerolog/log"
)

// Limits decide where an utterance starts and ends.
type Limits struct {
	// Threshold is the RMS level above which a frame counts as speech. Zero takes 200.
	Threshold float64
	// Silence is the trailing silence after confirmed speech that ends the capture. Zero takes 3 seconds.
	Silence time.Duration
	// Max is the longest capture. Zero means no limit.
	Max time.Duration
	// Confirm is how long speech lasts before it confirms that the user talks. Zero takes 300 ms.
	Confirm time.Duration
	// Dip is how long a quiet gap lasts before it resets an unconfirmed attempt, or ends a stretch that resumed after a pause. Zero
	// takes 300 ms.
	Dip time.Duration
	// Wait is how long a capture waits for confirmed speech before it ends. Zero takes 15 seconds.
	Wait time.Duration
	// Shortest is the length below which a capture is discarded. Zero takes 300 ms.
	Shortest time.Duration
}

// Default limits.
const (
	defaultThreshold = 200
	defaultSilence   = 3 * time.Second
	defaultMax       = 2 * time.Minute
	defaultConfirm   = 300 * time.Millisecond
	defaultDip       = 300 * time.Millisecond
	defaultWait      = 15 * time.Second
	defaultShortest  = 300 * time.Millisecond
)

// DefaultLimits returns the limits voice mode uses when the profile sets none.
func DefaultLimits() Limits {
	return Limits{Threshold: defaultThreshold, Silence: defaultSilence, Max: defaultMax, Confirm: defaultConfirm, Dip: defaultDip,
		Wait: defaultWait, Shortest: defaultShortest}
}

// resolved fills the zero fields that have a default.
func (l Limits) resolved() Limits {
	if l.Threshold <= 0 {
		l.Threshold = defaultThreshold
	}
	if l.Silence <= 0 {
		l.Silence = defaultSilence
	}
	if l.Max < 0 {
		l.Max = 0
	}
	if l.Confirm <= 0 {
		l.Confirm = defaultConfirm
	}
	if l.Dip <= 0 {
		l.Dip = defaultDip
	}
	if l.Wait <= 0 {
		l.Wait = defaultWait
	}
	if l.Shortest <= 0 {
		l.Shortest = defaultShortest
	}
	return l
}

// Verdict is what one frame tells about the capture.
type Verdict int

const (
	// Pending means nothing changed
	Pending Verdict = iota
	// Confirmed means this frame confirmed that the user talks, which is reported once
	Confirmed
	// Ended means the capture should end, for the reason Endpointer.Reason gives
	Ended
)

// Reason says why a capture ended.
type Reason string

const (
	// EndSilence is trailing silence after confirmed speech
	EndSilence Reason = "silence"
	// EndNoSpeech is no confirmed speech within the wait
	EndNoSpeech Reason = "no_speech"
	// EndMax is the longest capture reached
	EndMax Reason = "max"
)

// Endpointer follows one capture frame by frame and tells when speech is confirmed and when the capture should end.
type Endpointer struct {
	limits  Limits
	started time.Time
	samples int
	peak    int
	reason  Reason
	// Clocks of speech confirmation and of trailing silence
	spoken       bool
	speechStart  time.Time
	dipStart     time.Time
	silenceStart time.Time
	resumeStart  time.Time
	resumeDip    time.Time
}

// NewEndpointer starts following a capture that starts at now. Zero limits take their defaults, and a zero Max means no limit.
func NewEndpointer(l Limits, now time.Time) *Endpointer {
	return &Endpointer{limits: l.resolved(), started: now}
}

// Limits returns the limits in force.
func (e *Endpointer) Limits() Limits { return e.limits }

// Reason returns why Feed returned Ended, or "" before it did.
func (e *Endpointer) Reason() Reason { return e.reason }

// Spoken reports whether speech was confirmed.
func (e *Endpointer) Spoken() bool { return e.spoken }

// Peak returns the highest frame level fed so far, as the integer part of its RMS.
func (e *Endpointer) Peak() int { return e.peak }

// Seconds returns how much audio was fed so far, counted in samples at Rate.
func (e *Endpointer) Seconds() float64 { return float64(e.samples) / Rate }

// Keep reports whether the capture is worth transcribing: long enough and loud enough at its peak.
func (e *Endpointer) Keep() bool {
	if e.samples < int(float64(Rate)*e.limits.Shortest.Seconds()) {
		log.Debug().Msgf("Recording too short (%d samples), discarding", e.samples)
		return false
	}
	if float64(e.peak) < e.limits.Threshold {
		log.Info().Msgf("Recording too quiet (peak RMS=%d < %d), discarding", e.peak, int(e.limits.Threshold))
		return false
	}
	return true
}

// Feed takes the next frame of the capture, heard at now.
func (e *Endpointer) Feed(frame []int16, now time.Time) Verdict {
	if e.reason != "" {
		return Ended
	}
	e.samples += len(frame)
	level := int(RMS(frame))
	e.peak = max(e.peak, level)
	was := e.spoken
	e.track(level, now)
	if reason := e.over(level, now); reason != "" {
		e.reason = reason
		return Ended
	}
	if e.spoken && !was {
		return Confirmed
	}
	return Pending
}

// track updates speech confirmation and resets the silence clock when speech resumes after a pause.
func (e *Endpointer) track(rms int, now time.Time) {
	switch {
	case float64(rms) > e.limits.Threshold:
		e.dipStart = time.Time{}
		if e.speechStart.IsZero() {
			e.speechStart = now
		} else if !e.spoken && now.Sub(e.speechStart) >= e.limits.Confirm {
			e.spoken = true
			log.Debug().Msgf("Speech confirmed (%.2fs above threshold)", now.Sub(e.speechStart).Seconds())
		}
		if !e.spoken {
			e.silenceStart = time.Time{}
			return
		}
		e.resumeDip = time.Time{}
		if e.resumeStart.IsZero() {
			e.resumeStart = now
		} else if now.Sub(e.resumeStart) >= e.limits.Confirm {
			e.silenceStart, e.resumeStart = time.Time{}, time.Time{}
		}
	case e.spoken:
		if !e.resumeStart.IsZero() {
			if e.resumeDip.IsZero() {
				e.resumeDip = now
			} else if now.Sub(e.resumeDip) >= e.limits.Dip {
				e.resumeStart, e.resumeDip = time.Time{}, time.Time{}
			}
		}
	case !e.speechStart.IsZero():
		if e.dipStart.IsZero() {
			e.dipStart = now
		} else if now.Sub(e.dipStart) >= e.limits.Dip {
			log.Debug().Msgf("Speech attempt reset (dip lasted %.2fs)", now.Sub(e.dipStart).Seconds())
			e.speechStart, e.dipStart = time.Time{}, time.Time{}
		}
	}
}

// over returns why the capture should end: trailing silence, no speech within the wait, or the longest capture. It returns "" while the
// capture goes on.
func (e *Endpointer) over(rms int, now time.Time) Reason {
	elapsed := now.Sub(e.started)
	if e.spoken && float64(rms) <= e.limits.Threshold {
		if e.silenceStart.IsZero() {
			e.silenceStart = now
		} else if now.Sub(e.silenceStart) >= e.limits.Silence {
			log.Info().Msgf("Silence detected (%.1fs), auto-stopping", e.limits.Silence.Seconds())
			return EndSilence
		}
	} else if !e.spoken && elapsed >= e.limits.Wait {
		log.Info().Msgf("No speech within %.0fs, auto-stopping", e.limits.Wait.Seconds())
		return EndNoSpeech
	}
	if e.limits.Max > 0 && elapsed >= e.limits.Max {
		log.Info().Msgf("Max recording length reached (%.0fs), auto-stopping", e.limits.Max.Seconds())
		return EndMax
	}
	return ""
}
