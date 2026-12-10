package voice

import (
	"encoding/binary"
	"math"
	"math/rand/v2"
	"sync"
	"time"
)

// Ambient bed fade-in/out duration, post-speech release duration, and max patience frames for a stalled speech line.
const (
	bedFade     = 200 * time.Millisecond
	bedRelease  = 400 * time.Millisecond
	linePatient = 25
)

// Mixer blends sequential speech lines, overlaid short clips, and a ducked looping ambient bed in 48 kHz stereo PCM.
type Mixer struct {
	mu     sync.Mutex
	lines  []*Line
	layers []*layer
	bed    []byte
	// Playback cursor, enable state, and current gain of the ambient bed.
	at    int
	bedOn bool
	level float64
	// True after speech ducked the bed so it releases more gradually afterward.
	released bool
	// Target gains for idle ambient bed, ducked ambient bed, and foreground speech.
	ambient, duck, speech float64
	// Consecutive frames waited while the head line buffered more audio.
	waited int
	closed bool
	// Signaled whenever new audio or bed state is available to play.
	wake chan struct{}
}

func newMixer() *Mixer {
	return &Mixer{ambient: 0.18, duck: 0.06, speech: 1, wake: make(chan struct{}, 1)}
}

// Line represents a single queued speech stream played sequentially after earlier lines finish.
type Line struct {
	mixer *Mixer
	pcm   []byte
	ended bool
	// Timestamp of creation or last Write, used to detect stalled streams.
	fed  time.Time
	done chan struct{}
	once sync.Once
}

// layer represents an overlaid audio clip with an optional fade-in.
type layer struct {
	pcm          []byte
	fade, played int
}

// Tune sets target gains for idle ambient audio, ducked ambient audio, and speech.
func (m *Mixer) Tune(ambient, duck, speech float64) {
	m.mu.Lock()
	m.ambient, m.duck, m.speech = max(ambient, 0), max(duck, 0), max(speech, 0)
	m.mu.Unlock()
}

// Ambient sets the looping 48 kHz stereo PCM bed audio, or clears it when pcm is empty.
func (m *Mixer) Ambient(pcm []byte) {
	m.mu.Lock()
	m.bed, m.at = whole(pcm), 0
	m.mu.Unlock()
}

// Bed enables or disables playback of the ambient background loop.
func (m *Mixer) Bed(on bool) {
	m.mu.Lock()
	m.bedOn = on && len(m.bed) > 0 && !m.closed
	m.mu.Unlock()
	m.woke()
}

// Line opens and appends a new speech line to the playback queue.
func (m *Mixer) Line() *Line {
	line := &Line{mixer: m, fed: time.Now(), done: make(chan struct{})}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		line.finish()
		return line
	}
	m.lines = append(m.lines, line)
	return line
}

// Layer overlays a short PCM clip over active playback with a fade-in duration.
func (m *Mixer) Layer(pcm []byte, fade time.Duration) {
	if len(pcm) == 0 {
		return
	}
	m.mu.Lock()
	if !m.closed {
		m.layers = append(m.layers, &layer{pcm: whole(pcm), fade: int(fade / (frameLength * time.Millisecond))})
	}
	m.mu.Unlock()
	m.woke()
}

// Speaking reports whether any speech lines or overlay clips are active or queued.
func (m *Mixer) Speaking() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.lines) > 0 || len(m.layers) > 0
}

// Voicing reports whether foreground audio is currently ready to play without waiting for more samples.
func (m *Mixer) Voicing() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.settle()
	return m.voiced()
}

// Unstick drops the head line if it has stalled past after while another line is waiting behind it.
func (m *Mixer) Unstick(after time.Duration) {
	m.mu.Lock()
	m.settle()
	var stuck *Line
	if len(m.lines) > 1 && after > 0 && !m.voiced() && time.Since(m.lines[0].fed) > after {
		stuck = m.lines[0]
		stuck.pcm, stuck.ended = nil, true
		m.lines, m.waited = m.lines[1:], 0
	}
	m.mu.Unlock()
	if stuck != nil {
		stuck.finish()
		m.woke()
	}
}

// Hush immediately discards all active and queued speech lines and overlay clips.
func (m *Mixer) Hush() {
	m.mu.Lock()
	lines := m.lines
	m.lines, m.layers, m.waited = nil, nil, 0
	m.mu.Unlock()
	for _, line := range lines {
		line.finish()
	}
}

// close shuts down the mixer and discards all audio.
func (m *Mixer) close() {
	m.mu.Lock()
	m.closed, m.bedOn, m.bed = true, false, nil
	m.mu.Unlock()
	m.Hush()
	m.woke()
}

func (m *Mixer) woke() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// whole pads pcm with zero bytes to an integer multiple of frameBytes.
func whole(pcm []byte) []byte {
	if len(pcm) == 0 {
		return nil
	}
	out := make([]byte, (len(pcm)+frameBytes-1)/frameBytes*frameBytes)
	copy(out, pcm)
	return out
}

// Write appends 48 kHz stereo PCM to the line unless it has ended or been cut.
func (l *Line) Write(pcm []byte) {
	m := l.mixer
	m.mu.Lock()
	if !l.ended && !l.finished() {
		l.pcm, l.fed = append(l.pcm, pcm...), time.Now()
	}
	m.mu.Unlock()
	m.woke()
}

// Held returns the duration of unplayed audio currently buffered in the line.
func (l *Line) Held() time.Duration {
	m := l.mixer
	m.mu.Lock()
	defer m.mu.Unlock()
	return time.Duration(len(l.pcm)/frameBytes) * frameLength * time.Millisecond
}

// End marks the line complete so it finishes once its buffered audio plays out.
func (l *Line) End() {
	m := l.mixer
	m.mu.Lock()
	l.ended = true
	m.mu.Unlock()
	m.woke()
}

// Cut immediately cancels the line and removes it from the mixer.
func (l *Line) Cut() {
	m := l.mixer
	m.mu.Lock()
	for i, line := range m.lines {
		if line == l {
			m.lines = append(m.lines[:i:i], m.lines[i+1:]...)
			if i == 0 {
				m.waited = 0
			}
			break
		}
	}
	l.pcm, l.ended = nil, true
	m.mu.Unlock()
	l.finish()
}

// Done returns a channel closed when the line finishes playing or is cut.
func (l *Line) Done() <-chan struct{} { return l.done }

func (l *Line) finish() { l.once.Do(func() { close(l.done) }) }

func (l *Line) finished() bool {
	select {
	case <-l.done:
		return true
	default:
		return false
	}
}

// sounding reports whether the mixer has active audio or fading ambient playback.
func (m *Mixer) sounding() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	m.settle()
	// Only keep playing an already-fading bed if bed samples exist.
	return m.voiced() || m.bedding() || m.level > 0 && len(m.bed) > 0
}

// bedding reports whether the ambient bed is enabled and audible (caller holds m.mu).
func (m *Mixer) bedding() bool {
	return m.bedOn && len(m.bed) > 0 && (m.ambient > 0 || m.duck > 0)
}

// settle removes finished empty lines from the front of the queue (caller holds m.mu).
func (m *Mixer) settle() {
	for len(m.lines) > 0 && m.lines[0].ended && len(m.lines[0].pcm) == 0 {
		m.lines[0].finish()
		m.lines = m.lines[1:]
		m.waited = 0
	}
}

// voiced reports whether a full speech frame or overlay clip is ready to mix (caller holds m.mu).
func (m *Mixer) voiced() bool {
	if len(m.layers) > 0 {
		return true
	}
	if len(m.lines) == 0 {
		return false
	}
	first := m.lines[0]
	return len(first.pcm) >= frameBytes || first.ended && len(first.pcm) > 0
}

// frame mixes and returns the next 20 ms 48 kHz stereo frame, or false when idle.
// While a buffered line waits briefly for more samples, silence frames keep the stream continuous.
func (m *Mixer) frame() ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, false
	}
	m.settle()
	said := m.voiced()
	waiting := !said && len(m.lines) > 0
	if waiting {
		if m.waited++; m.waited > linePatient {
			waiting = false
		}
	} else {
		m.waited = 0
	}
	sum := make([]float32, frameBytes/2)
	add := func(pcm []byte, gain float64) {
		for i := 0; i+1 < len(pcm) && i/2 < len(sum); i += 2 {
			sum[i/2] += float32(float64(int16(binary.LittleEndian.Uint16(pcm[i:]))) * gain)
		}
	}
	if len(m.lines) > 0 {
		if first := m.lines[0]; len(first.pcm) >= frameBytes || first.ended && len(first.pcm) > 0 {
			take := min(frameBytes, len(first.pcm))
			add(first.pcm[:take], m.speech)
			first.pcm = first.pcm[take:]
		}
	}
	kept := m.layers[:0]
	for _, clip := range m.layers {
		gain := m.speech
		if clip.played < clip.fade {
			gain *= float64(clip.played+1) / float64(clip.fade)
		}
		clip.played++
		add(clip.pcm[:frameBytes], gain)
		if clip.pcm = clip.pcm[frameBytes:]; len(clip.pcm) > 0 {
			kept = append(kept, clip)
		}
	}
	clear(m.layers[len(kept):])
	m.layers = kept
	// Duck the ambient bed immediately during speech, then release smoothly afterward.
	fade := m.ambient / float64(bedFade/(frameLength*time.Millisecond))
	switch {
	case !m.bedding():
		m.level, m.released = max(0, m.level-max(fade, 0.01)), false
	case said:
		m.released = true
		if m.level > m.duck {
			m.level = m.duck
		} else {
			m.level = min(m.duck, m.level+fade)
		}
	default:
		step := fade
		if m.released {
			step = (m.ambient - m.duck) / float64(bedRelease/(frameLength*time.Millisecond))
		}
		if m.level = min(m.ambient, m.level+max(step, 0.001)); m.level >= m.ambient {
			m.released = false
		}
	}
	sounds := m.level > 0 && len(m.bed) > 0
	if sounds {
		if m.at+frameBytes > len(m.bed) {
			m.at = 0
		}
		add(m.bed[m.at:m.at+frameBytes], m.level)
		m.at += frameBytes
	}
	if !said && !waiting && !sounds && !m.bedding() {
		return nil, false
	}
	out := make([]byte, frameBytes)
	for i, sample := range sum {
		binary.LittleEndian.PutUint16(out[2*i:], uint16(int16(math.RoundToEven(float64(min(max(sample, -32768), 32767))))))
	}
	return out, true
}

// Hum generates a seamless looping ambient background of beating low sine tones and smoothed noise.
func Hum(length time.Duration) []byte {
	seconds := length.Seconds()
	count := int(float64(rate) * seconds)
	if count <= 0 {
		return nil
	}
	turns := func(hertz float64) float64 { return max(1, math.RoundToEven(hertz*seconds)) / seconds }
	low, beside, tremolo := 2*math.Pi*turns(110), 2*math.Pi*turns(110.5), 2*math.Pi*turns(0.5)
	random := rand.New(rand.NewPCG(7, 0))
	noise := make([]float64, count)
	for i := range noise {
		noise[i] = random.NormFloat64()
	}
	// Box-filter noise circularly over 64 samples so the loop wraps cleanly.
	const span = 64
	soft, running := make([]float64, count), 0.0
	for i := range span {
		running += noise[i%count]
	}
	for i := range count {
		soft[i] = running / span
		running += noise[(i+span)%count] - noise[i]
	}
	signal, peak := make([]float64, count), 0.0
	for i := range signal {
		t := float64(i) / rate
		signal[i] = (0.55*math.Sin(low*t)+0.45*math.Sin(beside*t))*(0.6+0.2*(1+math.Sin(tremolo*t))) + 0.08*soft[i]
		peak = max(peak, math.Abs(signal[i]))
	}
	if peak == 0 {
		peak = 1
	}
	out := make([]byte, count*channels*2)
	for i, v := range signal {
		sample := uint16(int16(v / peak * 0.5 * 32767))
		for channel := range channels {
			binary.LittleEndian.PutUint16(out[(i*channels+channel)*2:], sample)
		}
	}
	return out
}
