package voice

import (
	"encoding/binary"
	"math"
	"math/rand/v2"
	"sync"
	"time"
)

// How the sound a call plays moves: how long the background takes to come in and to go, how long it takes to come back up once speech
// ended, and how many frames a line that waits for more of its speech holds the call open before the bot stops speaking
const (
	bedFade     = 200 * time.Millisecond
	bedRelease  = 400 * time.Millisecond
	linePatient = 25
)

// What a call plays: speech a line at a time in the order the lines were opened, short clips laid over whatever plays, and a background
// that loops under both and gives way while anything is said. All of it is 48 kHz stereo sound
type Mixer struct {
	mu     sync.Mutex
	lines  []*Line
	layers []*layer
	bed    []byte
	// Where the background plays from, whether it is wanted, and how loud it is now
	at    int
	bedOn bool
	level float64
	// Something was said over the background, which comes back up slowly once it ended
	released bool
	// How loud the background is, how loud while something is said, and how loud speech is
	ambient, duck, speech float64
	// Frames in a row the line that plays gave nothing while more of it is to come
	waited int
	closed bool
	// Told whenever something was given to play
	wake chan struct{}
}

func newMixer() *Mixer {
	return &Mixer{ambient: 0.18, duck: 0.06, speech: 1, wake: make(chan struct{}, 1)}
}

// Speech that plays once the lines opened before it played: it is written to as it is made, and ended once no more comes
type Line struct {
	mixer *Mixer
	pcm   []byte
	ended bool
	// When the line was last given anything, its opening counting too
	fed  time.Time
	done chan struct{}
	once sync.Once
}

// A clip laid over whatever plays, coming in over a few frames
type layer struct {
	pcm          []byte
	fade, played int
}

// Sets how loud the background is, how loud it is while something is said, and how loud speech is
func (m *Mixer) Tune(ambient, duck, speech float64) {
	m.mu.Lock()
	m.ambient, m.duck, m.speech = max(ambient, 0), max(duck, 0), max(speech, 0)
	m.mu.Unlock()
}

// Gives the mixer the background it loops, none to have none
func (m *Mixer) Ambient(pcm []byte) {
	m.mu.Lock()
	m.bed, m.at = whole(pcm), 0
	m.mu.Unlock()
}

// Has the background play from now on, or go
func (m *Mixer) Bed(on bool) {
	m.mu.Lock()
	m.bedOn = on && len(m.bed) > 0 && !m.closed
	m.mu.Unlock()
	m.woke()
}

// Opens a line of speech after those open now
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

// Lays a clip over whatever plays, coming in over the time given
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

// Whether anything is said now or waits to be
func (m *Mixer) Speaking() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.lines) > 0 || len(m.layers) > 0
}

// Whether speech sounds now, rather than waits for more of itself to be made
func (m *Mixer) Voicing() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.settle()
	return m.voiced()
}

// Drops the line at the front when it gave nothing for this long while other speech waits behind it, so speech whose maker fell silent
// without ending it does not hold up what comes after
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

// Drops all speech at once, that which plays and that which waits
func (m *Mixer) Hush() {
	m.mu.Lock()
	lines := m.lines
	m.lines, m.layers, m.waited = nil, nil, 0
	m.mu.Unlock()
	for _, line := range lines {
		line.finish()
	}
}

// The call is over, so nothing plays any more and nothing waits to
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

// Sound cut or filled with silence to a whole number of frames
func whole(pcm []byte) []byte {
	if len(pcm) == 0 {
		return nil
	}
	out := make([]byte, (len(pcm)+frameBytes-1)/frameBytes*frameBytes)
	copy(out, pcm)
	return out
}

// More of the line's speech. Nothing is taken once the line ended or was dropped
func (l *Line) Write(pcm []byte) {
	m := l.mixer
	m.mu.Lock()
	if !l.ended && !l.finished() {
		l.pcm, l.fed = append(l.pcm, pcm...), time.Now()
	}
	m.mu.Unlock()
	m.woke()
}

// How long what the line holds and has not played yet lasts
func (l *Line) Held() time.Duration {
	m := l.mixer
	m.mu.Lock()
	defer m.mu.Unlock()
	return time.Duration(len(l.pcm)/frameBytes) * frameLength * time.Millisecond
}

// No more of the line comes: it is over once what it holds played
func (l *Line) End() {
	m := l.mixer
	m.mu.Lock()
	l.ended = true
	m.mu.Unlock()
	m.woke()
}

// Drops the line at once, what plays of it and what waits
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

// Closed once the line played to its end or was dropped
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

// Whether the mixer has anything to play now
func (m *Mixer) sounding() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	m.settle()
	// A background still fading out plays only while there is one to play
	return m.voiced() || m.bedding() || m.level > 0 && len(m.bed) > 0
}

// Whether the background is wanted and can be heard at all. Called with the mixer held
func (m *Mixer) bedding() bool {
	return m.bedOn && len(m.bed) > 0 && (m.ambient > 0 || m.duck > 0)
}

// Lets go of the lines at the front that ended with nothing left to play. Called with the mixer held
func (m *Mixer) settle() {
	for len(m.lines) > 0 && m.lines[0].ended && len(m.lines[0].pcm) == 0 {
		m.lines[0].finish()
		m.lines = m.lines[1:]
		m.waited = 0
	}
}

// Whether speech has sound to give now: a clip laid over, or a frame of the line that plays, the last of a line that ended being
// filled with silence. Called with the mixer held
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

// The next 20 milliseconds of sound, false once nothing is left to play. A line that waits for more of its speech holds the call open
// with silence for a moment, so a pause in what is being made does not sound as the end of it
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
	// The background gives way at once when something is said, comes back up slowly after it, and fades in and out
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

// A background that loops without a seam, made here for a profile that names no sound of its own: two low tones a hair apart that beat
// slowly against each other, under a tremolo, with a little soft noise. Every tone turns a whole number of times in the loop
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
	// The noise is smoothed over 64 samples, around the loop so its ends meet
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
