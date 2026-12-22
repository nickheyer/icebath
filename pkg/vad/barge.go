package vad

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/rs/zerolog/log"
)

// BargeLimits decide when the user talks over a spoken reply.
type BargeLimits struct {
	// Multiplier is the trigger as a multiple of the ambient floor. Zero takes 3.
	Multiplier float64
	// Grace is how long after playback starts a loud frame does not count. Zero means no grace.
	Grace time.Duration
	// Calibration is how much ambient audio is measured before the floor locks. Zero takes 450 ms.
	Calibration time.Duration
	// Trip is the window of which 80% must be above the trigger. Zero takes 300 ms.
	Trip time.Duration
	// PlaybackTrigger is the lowest trigger while a reply plays, above the speaker's bleed. Zero takes 1500.
	PlaybackTrigger float64
	// Ceiling is the highest trigger. Zero takes 4000.
	Ceiling float64
	// Quiet is the RMS level below which a frame is silence. Zero takes 200.
	Quiet float64
}

// Default barge-in limits.
const (
	defaultMultiplier      = 3.0
	defaultGrace           = 500 * time.Millisecond
	defaultCalibration     = 450 * time.Millisecond
	defaultTrip            = 300 * time.Millisecond
	defaultPlaybackTrigger = 1500.0
	defaultCeiling         = 4000.0
	defaultQuiet           = 200.0
	// ambientKeep is the number of ambient frames the floor is measured over
	ambientKeep = 100
	// regrace is the number of frames without playback after which a new playback start gets a new grace window
	regrace = 33
)

// DefaultBargeLimits returns the limits voice mode uses when the profile sets none.
func DefaultBargeLimits() BargeLimits {
	return BargeLimits{Multiplier: defaultMultiplier, Grace: defaultGrace, Calibration: defaultCalibration, Trip: defaultTrip,
		PlaybackTrigger: defaultPlaybackTrigger, Ceiling: defaultCeiling, Quiet: defaultQuiet}
}

// Phase is when the user talked over a reply.
type Phase string

const (
	// NoPhase means nobody talked over the reply
	NoPhase Phase = ""
	// Playback means the reply was playing
	Playback Phase = "playback"
	// Generation means the reply was still being written and nothing played
	Generation Phase = "generation"
)

// Barge detects speech that interrupts a reply, against an ambient floor it calibrates and keeps measuring while nothing plays.
type Barge struct {
	mult        float64
	playback    float64
	ceiling     float64
	quiet       float64
	calibration int
	grace       int
	needed      int
	ambient     *Ring[float64]
	recent      *Ring[bool]
	floor       float64
	locked      bool
	wasPlaying  bool
	seen        bool
	left        int
	index       int
	since       int
}

// NewBarge returns a detector that has not calibrated yet. Durations count in 30 ms frames.
func NewBarge(l BargeLimits) *Barge {
	if l.Multiplier <= 0 {
		l.Multiplier = defaultMultiplier
	}
	if l.Calibration <= 0 {
		l.Calibration = defaultCalibration
	}
	if l.Trip <= 0 {
		l.Trip = defaultTrip
	}
	if l.PlaybackTrigger <= 0 {
		l.PlaybackTrigger = defaultPlaybackTrigger
	}
	if l.Ceiling <= 0 {
		l.Ceiling = defaultCeiling
	}
	if l.Quiet <= 0 {
		l.Quiet = defaultQuiet
	}
	trip := max(1, Frames(l.Trip))
	return &Barge{mult: l.Multiplier, playback: l.PlaybackTrigger, ceiling: l.Ceiling, quiet: l.Quiet,
		calibration: max(1, Frames(l.Calibration)), grace: max(0, Frames(l.Grace)), needed: max(1, int(math.RoundToEven(float64(trip)*0.8))),
		ambient: NewRing[float64](ambientKeep), recent: NewRing[bool](trip), floor: l.Quiet, since: 10_000}
}

// Floor returns the ambient floor the trigger is measured against.
func (b *Barge) Floor() float64 { return b.floor }

// trace writes a barge-in trace line at debug level.
func (b *Barge) trace(text string) {
	log.Debug().Msg("Voice interrupt: " + text)
}

// percentile returns the p-th percentile of values, interpolating linearly between ranks.
func percentile(values []float64, p float64) float64 {
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	rank := float64(len(sorted)-1) * p / 100
	lo := int(rank)
	if lo >= len(sorted)-1 {
		return sorted[len(sorted)-1]
	}
	return sorted[lo] + (sorted[lo+1]-sorted[lo])*(rank-float64(lo))
}

// measure returns the 90th percentile of the ambient frames and the floor it gives.
func (b *Barge) measure() (float64, float64) {
	pct := b.quiet
	if items := b.ambient.Items(); len(items) > 0 {
		pct = percentile(items, 90)
	}
	return pct, max(pct, b.quiet)
}

// calibrate collects ambient frames until the floor locks, which it does at once when playback starts.
func (b *Barge) calibrate(level float64, playing bool) bool {
	if !playing {
		b.ambient.Add(level)
	}
	if b.ambient.Len() >= b.calibration || playing {
		var pct float64
		pct, b.floor = b.measure()
		b.locked = true
		b.trace(fmt.Sprintf("calibrated quiet floor=%.0f (pct90=%.0f, %d blocks, mult=%s)", b.floor, pct, b.ambient.Len(),
			strconv.FormatFloat(b.mult, 'g', 6, 64)))
	}
	return b.locked
}

// track starts the grace window when playback starts, unless playback stopped only briefly before.
func (b *Barge) track(playing bool) {
	if playing && !b.wasPlaying {
		if !b.seen || b.since > regrace {
			b.left = b.grace
			b.trace(fmt.Sprintf("playback started (block=%d), grace %dms", b.index, b.grace*FrameMS))
		}
		b.seen = true
	}
	b.wasPlaying = playing
	if playing {
		b.since = 0
	} else {
		b.since++
	}
}

// Feed takes the level of the next 30 ms frame and whether a reply plays, and returns the phase when the user talked over the reply.
func (b *Barge) Feed(level float64, playing bool) Phase {
	b.index++
	if !b.locked && !b.calibrate(level, playing) {
		return NoPhase
	}
	b.track(playing)
	low := b.quiet * 2
	if playing {
		low = b.playback
	}
	trigger := min(max(b.floor*b.mult, low), b.ceiling)
	if !playing && level < trigger {
		b.ambient.Add(level)
		_, b.floor = b.measure()
	}
	above := level >= trigger
	if above && b.left > 0 {
		b.trace(fmt.Sprintf("grace suppression: block=%d rms=%.0f trigger=%.0f (%d blocks left)", b.index, level, trigger, b.left))
		above = false
	}
	if b.left > 0 {
		b.left--
	}
	b.recent.Add(above)
	phase := Generation
	if playing {
		phase = Playback
	}
	window := 0
	for _, v := range b.recent.Items() {
		if v {
			window++
		}
	}
	if level >= trigger*0.5 {
		b.trace(fmt.Sprintf("block=%d rms=%.0f floor=%.0f trigger=%.0f above=%t window=%d/%d phase=%s", b.index, level, b.floor, trigger,
			above, window, b.needed, phase))
	}
	if !above || window < b.needed {
		return NoPhase
	}
	b.trace(fmt.Sprintf("TRIPPED (%s): block=%d rms=%.0f floor=%.0f trigger=%.0f window=%d/%d", phase, b.index, level, b.floor, trigger,
		window, b.recent.Len()))
	return phase
}

// Closing ends the capture that follows a barge-in: after a stretch of consecutive quiet frames, or at the longest capture.
type Closing struct {
	quiet   float64
	closing int
	limit   int
	run     int
	fed     int
}

// Default ending of a barge-in capture.
const (
	defaultClosing = 1250 * time.Millisecond
	defaultLimit   = 30 * time.Second
)

// NewClosing returns the ending rule of a barge-in capture. Zero quiet takes 200, zero closing 1250 ms, and zero limit 30 seconds.
func NewClosing(quiet float64, closing, limit time.Duration) *Closing {
	if quiet <= 0 {
		quiet = defaultQuiet
	}
	if closing <= 0 {
		closing = defaultClosing
	}
	if limit <= 0 {
		limit = defaultLimit
	}
	return &Closing{quiet: quiet, closing: max(1, Frames(closing)), limit: max(1, Frames(limit))}
}

// Feed takes the next frame and reports whether the capture should end.
func (c *Closing) Feed(frame []int16) bool {
	c.fed++
	if RMS(frame) < c.quiet {
		c.run++
	} else {
		c.run = 0
	}
	return c.run >= c.closing || c.fed >= c.limit
}
