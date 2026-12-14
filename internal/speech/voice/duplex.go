package voice

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/portaudio"
)

const (
	// Minimum RMS trigger during audio playback to exceed speaker bleed
	playbackTrigger = 1500.0
	triggerCeiling  = 4000.0
	// Duration of each audio analysis block in milliseconds
	blockMS = 30
)

// blocks converts milliseconds to a count of 30 ms blocks.
func blocks(ms int) int { return ms / blockMS }

// ring is a fixed-capacity buffer that drops the oldest item when full.
type ring[T any] struct {
	items []T
	limit int
}

func (r *ring[T]) add(v T) {
	r.items = append(r.items, v)
	if len(r.items) > r.limit {
		r.items = r.items[len(r.items)-r.limit:]
	}
}

// percentile returns the p-th percentile of values using linear interpolation.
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

// barge detects user speech interrupting audio playback using a calibrated noise floor and sliding window.
type barge struct {
	mode        *Mode
	mult        float64
	calibration int
	grace       int
	needed      int
	ambient     *ring[float64]
	recent      *ring[bool]
	floor       float64
	locked      bool
	wasPlaying  bool
	seen        bool
	left        int
	index       int
	since       int
}

func newBarge(m *Mode, mult float64, calibration, trip, grace int) *barge {
	return &barge{mode: m, mult: mult, calibration: calibration, grace: grace, needed: max(1, int(math.RoundToEven(float64(trip)*0.8))),
		ambient: &ring[float64]{limit: 100}, recent: &ring[bool]{limit: trip}, floor: silenceRMS, since: 10_000}
}

// log writes a barge-in trace message at info level when voice debug is enabled, or debug level otherwise.
func (b *barge) log(text string) {
	if b.mode.mode().GetDebug() {
		log.Info().Msg("Voice interrupt: " + text)
		return
	}
	log.Debug().Msg(text)
}

// measure returns the 90th percentile of ambient blocks and the effective noise floor.
func (b *barge) measure() (float64, float64) {
	pct := float64(silenceRMS)
	if len(b.ambient.items) > 0 {
		pct = percentile(b.ambient.items, 90)
	}
	return pct, max(pct, float64(silenceRMS))
}

// calibrate collects ambient blocks until the noise floor locks or playback begins.
func (b *barge) calibrate(level float64, playing bool) bool {
	if !playing {
		b.ambient.add(level)
	}
	if len(b.ambient.items) >= b.calibration || playing {
		var pct float64
		pct, b.floor = b.measure()
		b.locked = true
		b.log(fmt.Sprintf("calibrated quiet floor=%.0f (pct90=%.0f, %d blocks, mult=%s)", b.floor, pct, len(b.ambient.items),
			strconv.FormatFloat(b.mult, 'g', 6, 64)))
	}
	return b.locked
}

// track starts the post-playback grace window when new audio playback begins.
func (b *barge) track(playing bool) {
	if playing && !b.wasPlaying {
		if !b.seen || b.since > 33 {
			b.left = b.grace
			b.log(fmt.Sprintf("playback started (block=%d), grace %dms", b.index, b.grace*blockMS))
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

// feed processes one audio block and returns the interrupted phase ("playback" or "generation"), or an empty string.
func (b *barge) feed(level float64, playing bool) string {
	b.index++
	if !b.locked && !b.calibrate(level, playing) {
		return ""
	}
	b.track(playing)
	low := float64(silenceRMS) * 2
	if playing {
		low = playbackTrigger
	}
	trigger := min(max(b.floor*b.mult, low), triggerCeiling)
	if !playing && level < trigger {
		b.ambient.add(level)
		_, b.floor = b.measure()
	}
	above := level >= trigger
	if above && b.left > 0 {
		b.log(fmt.Sprintf("grace suppression: block=%d rms=%.0f trigger=%.0f (%d blocks left)", b.index, level, trigger, b.left))
		above = false
	}
	if b.left > 0 {
		b.left--
	}
	b.recent.add(above)
	phase := "generation"
	if playing {
		phase = "playback"
	}
	window := 0
	for _, v := range b.recent.items {
		if v {
			window++
		}
	}
	if level >= trigger*0.5 {
		b.log(fmt.Sprintf("block=%d rms=%.0f floor=%.0f trigger=%.0f above=%t window=%d/%d phase=%s", b.index, level, b.floor, trigger, above, window,
			b.needed, phase))
	}
	if !above || window < b.needed {
		return ""
	}
	b.log(fmt.Sprintf("TRIPPED (%s): block=%d rms=%.0f floor=%.0f trigger=%.0f window=%d/%d", phase, b.index, level, b.floor, trigger, window,
		len(b.recent.items)))
	return phase
}

// listen monitors microphone input during response generation or playback to handle barge-in speech as the next user message.
func (m *Mode) listen(ctx context.Context) {
	m.mu.Lock()
	if m.duplex || m.closed {
		m.mu.Unlock()
		return
	}
	duplexCtx, duplexCancel := context.WithCancel(context.WithoutCancel(ctx))
	m.duplex = true
	m.duplexOff = false
	m.duplexCancel = duplexCancel
	m.duplexWG.Add(1)
	m.mu.Unlock()
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Debug().Msgf("full-duplex listener failed: %v", r)
			}
			duplexCancel()
			m.mu.Lock()
			m.duplex = false
			m.duplexCancel = nil
			m.mu.Unlock()
			m.duplexWG.Done()
		}()
		enabled := func() bool {
			m.mu.Lock()
			stopped := m.closed || m.duplexOff
			m.mu.Unlock()
			return !stopped && m.mode().GetInput()
		}
		// Stop pre-barge-in monitoring once voice input is turned off or the response finishes.
		live := func() bool {
			if !enabled() {
				return false
			}
			if m.speaking() {
				return true
			}
			m.mu.Lock()
			reply := m.reply
			m.mu.Unlock()
			return reply != nil && reply.live()
		}
		mode := m.mode()
		phase, path := m.overheard(live, enabled, mode.GetBargeInMultiplier(), max(0, int(mode.GetBargeInGrace()*1000)))
		if path == "" {
			return
		}
		defer os.Remove(path)
		if !enabled() {
			return
		}
		t, err := m.backend.transcribe(duplexCtx, path)
		if err != nil {
			log.Debug().Msgf("full-duplex listener failed: %s", err)
			return
		}
		if !t.Success || !enabled() {
			return
		}
		text := strings.TrimSpace(t.Text)
		if text == "" || t.Filtered {
			return
		}
		m.mu.Lock()
		said := string(m.spoken)
		m.mu.Unlock()
		if phase == "playback" && speech.Echo(text, said) {
			log.Debug().Msg("full-duplex listener: dropped capture matching spoken reply (speaker bleed)")
			return
		}
		if m.StopPhrase(text) {
			m.Off(duplexCtx)
			m.halt(true, text)
			return
		}
		if !enabled() {
			return
		}
		if m.events.Transcript != nil {
			call(func() { m.events.Transcript(text) })
		}
	}()
}

// overheard reads 30 ms blocks while live returns true, interrupting playback on speech and recording until silence while captureLive stays true.
func (m *Mode) overheard(live, captureLive func() bool, mult float64, graceMS int) (string, string) {
	pa, err := audio()
	if err != nil {
		return "", ""
	}
	block := sampleRate * blockMS / 1000
	stream, err := pa.OpenInput(portaudio.StreamParams{SampleRate: sampleRate, Channels: 1, BlockSize: block}, nil)
	if err != nil {
		log.Debug().Msgf("Full-duplex listener failed: %s", err)
		return "", ""
	}
	if err := stream.Start(); err != nil {
		stream.Close()
		log.Debug().Msgf("Full-duplex listener failed: %s", err)
		return "", ""
	}
	m.mu.Lock()
	abortNow := m.closed || m.duplexOff
	if !abortNow {
		m.duplexStream = stream
	}
	m.mu.Unlock()
	if abortNow {
		stream.Abort()
		stream.Close()
		return "", ""
	}
	defer func() {
		m.mu.Lock()
		if m.duplexStream == stream {
			m.duplexStream = nil
		}
		aborted := m.closed || m.duplexOff
		m.mu.Unlock()
		if aborted {
			stream.Abort()
		} else {
			stream.Stop()
		}
		stream.Close()
	}()
	detector := newBarge(m, mult, max(1, blocks(450)), max(1, blocks(300)), max(0, blocks(graceMS)))
	preRoll := &ring[[]int16]{limit: max(1, blocks(1200))}
	for live() {
		data, _, err := stream.Read(block)
		if err != nil {
			log.Debug().Msgf("Full-duplex listener failed: %s", err)
			return "", ""
		}
		preRoll.add(data)
		phase := detector.feed(rms(data), m.player.sounding())
		if phase == "" {
			continue
		}
		m.tripped(phase)
		path, err := m.untilQuiet(captureLive, stream, block, preRoll.items, max(1, blocks(1250)), max(1, blocks(30_000)))
		if err != nil || !captureLive() {
			if path != "" {
				_ = os.Remove(path)
			}
			if err != nil {
				log.Debug().Msgf("Full-duplex listener failed: %s", err)
			}
			return "", ""
		}
		return phase, path
	}
	return "", ""
}

// tripped marks the session interrupted, cuts active speech, and notifies the interrupt callback.
func (m *Mode) tripped(phase string) {
	if phase == "playback" {
		log.Debug().Msg("TTS CUT: full-duplex listener tripped during playback")
	} else {
		log.Debug().Msg("full-duplex listener tripped during generation; interrupting turn")
	}
	m.mu.Lock()
	m.interrupted = true
	m.mu.Unlock()
	m.drop()
	if m.events.Interrupted != nil {
		call(m.events.Interrupted)
	}
}

// untilQuiet records audio after the pre-roll until trailing silence or limit, then writes a WAV file.
func (m *Mode) untilQuiet(live func() bool, stream *portaudio.Stream, block int, preRoll [][]int16, closing, limit int) (string, error) {
	frames := slices.Clone(preRoll)
	quiet := 0
	for range limit {
		if !live() {
			stream.Abort()
			return "", errors.New("duplex stopped")
		}
		data, _, err := stream.Read(block)
		if err != nil {
			return "", err
		}
		frames = append(frames, data)
		if rms(data) < silenceRMS {
			quiet++
		} else {
			quiet = 0
		}
		if quiet >= closing {
			break
		}
	}
	var data []int16
	for _, f := range frames {
		data = append(data, f...)
	}
	path, err := recordingPath("wav")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(path, speech.WAV(speech.PCMBytes(data), sampleRate, channels, sampleBits), 0o600); err != nil {
		return "", err
	}
	log.Info().Msgf("WAV written: %s (%d bytes)", path, 44+2*len(data))
	return path, nil
}
