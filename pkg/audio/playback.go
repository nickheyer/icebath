package audio

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/speech/portaudio"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/vad"
)

// Player limits.
const (
	// reinits is the number of times a failing PortAudio output stream is opened again before PCM falls back to files
	reinits = 3
	// clipQueue is the number of chunks a clip buffers ahead of playback before Write waits
	clipQueue = 64
	// clipsAhead is the number of clips queued behind the one playing
	clipsAhead = 1024
	// playerTimeout bounds one run of a player program
	playerTimeout = 300 * time.Second
	// piece is how much audio one write to the output stream carries, and how often the progress of a clip is told while it plays
	piece = 20 * time.Millisecond
	// wslLead is the silence a fresh output stream starts with in WSL, whose sound server drops the start of a stream, and how long the
	// audio after it fades in
	wslLead = 100 * time.Millisecond
	// wslTrail is the silence played before an output stream stops in WSL, so its sound server does not drop the end of the speech
	wslTrail = 50 * time.Millisecond
)

// ErrCut is what Write returns for a clip that Cut stopped.
var ErrCut = errors.New("Playback was cut.")

// Player plays clips of audio in order on a speaker of this computer and tells what sounded. PCM streams to a PortAudio output stream as
// it arrives, and so do WAV files of 16-bit PCM. Other files, and all audio where PortAudio cannot play, play through a player program
// such as afplay, ffplay or aplay. It is safe for concurrent use, and Write waits only while the clip is far ahead of playback.
type Player struct {
	device any
	env    []string

	mu      sync.Mutex
	clips   chan *clip
	current *clip
	cut     chan struct{}
	closed  bool
	running *program
	done    chan struct{}
	// live is the output stream as Cut sees it
	live *portaudio.Stream
	// trailing counts the clips whose end still sounds on the output stream after the playing goroutine moved on
	trailing sync.WaitGroup

	playing atomic.Int32
	// The output stream of the PCM clips, owned by the playing goroutine: its rate, the reopenings it had, how long a sample written to it
	// takes to sound, and in WSL how many samples of the audio after its silent start fade in and how many did
	stream  *portaudio.Stream
	rate    int
	reinit  int
	latency time.Duration
	fade    int
	faded   int
}

// clip is one piece of audio and what to tell about it.
type clip struct {
	format string
	rate   int
	data   chan []byte
	cut    <-chan struct{}
	ended  bool
	finish func(played time.Duration, cut bool)
	// progress is told how much of the clip has sounded while it plays, nil while nobody follows it, and told is the most it was told, so
	// what it is told never goes back
	progress func(played time.Duration)
	told     time.Duration
}

// program is a running player program.
type program struct {
	cmd     *exec.Cmd
	done    chan struct{}
	stopped atomic.Bool
}

// NewPlayer returns a player on the speaker selector names: nil for the system default, an index, or a name that the device's
// "name, host API" contains word by word. Player programs run with env, or with this process's environment when env is nil.
func NewPlayer(selector any, env []string) *Player {
	p := &Player{device: selector, env: env, clips: make(chan *clip, clipsAhead), cut: make(chan struct{}), done: make(chan struct{})}
	go p.play()
	return p
}

// Clip starts a clip in format, "pcm" for 16-bit mono samples at rate, or a file extension such as "mp3" or "wav". The clip before it
// ends there if End was not called for it.
func (p *Player) Clip(format string, rate int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return ErrCut
	}
	p.endCurrent(nil)
	c := &clip{format: strings.ToLower(strings.TrimPrefix(format, ".")), rate: rate, data: make(chan []byte, clipQueue), cut: p.cut}
	select {
	case p.clips <- c:
	default:
		return errors.New("Too many clips are waiting to play.")
	}
	p.current = c
	return nil
}

// Follow has progress told how much of the current clip has sounded on the speaker while it plays. For audio on the output stream that
// is what the stream took less what it still holds, its latency, told after each 20 ms the stream takes and every 20 ms while the clip's
// end still sounds after the clip ended; for a file a player program plays, how long the program has played it, told every 20 ms. What
// progress is told never goes back and is never told after the finish End gave, which tells the whole.
func (p *Player) Follow(progress func(played time.Duration)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.current != nil {
		p.current.progress = progress
	}
}

// Write passes bytes of the current clip. It returns ErrCut once Cut stopped the clip.
func (p *Player) Write(data []byte) error {
	p.mu.Lock()
	c := p.current
	p.mu.Unlock()
	if c == nil {
		return errors.New("Audio arrived before its clip started.")
	}
	if len(data) == 0 {
		return nil
	}
	select {
	case <-c.cut:
		return ErrCut
	default:
	}
	chunk := append([]byte(nil), data...)
	select {
	case c.data <- chunk:
		return nil
	case <-c.cut:
		return ErrCut
	}
}

// End marks the current clip complete. finish, when not nil, is called once the clip ended, with how much of it sounded, and cut set when
// it stopped before its end: Cut or Close stopped it, or the speaker could not play the rest. A clip ends once its last samples sounded,
// not when they were written, so its finish may come while the next clip already plays. A clip without audio ends at once and is not cut.
func (p *Player) End(finish func(played time.Duration, cut bool)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.endCurrent(finish)
}

// endCurrent closes the current clip's data. p.mu is held.
func (p *Player) endCurrent(finish func(played time.Duration, cut bool)) {
	c := p.current
	if c == nil {
		return
	}
	p.current = nil
	c.finish = finish
	c.ended = true
	close(c.data)
}

// Playing reports whether a clip is playing now, the end of one that still sounds included.
func (p *Player) Playing() bool {
	return p.playing.Load() > 0
}

// Cut stops what plays at once and drops every clip queued, without waiting for the speaker.
func (p *Player) Cut() {
	p.mu.Lock()
	close(p.cut)
	p.cut = make(chan struct{})
	running, live := p.running, p.live
	p.mu.Unlock()
	stopRunning(running)
	if live != nil {
		// Aborting drops what the stream holds and returns a write that waits on it.
		live.Abort()
	}
}

// Close cuts what plays and every clip queued, and stops the player. It returns once the clips it cut were told, so neither a finish nor
// a progress may call Close.
func (p *Player) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.endCurrent(nil)
	close(p.clips)
	p.mu.Unlock()
	p.Cut()
	<-p.done
	p.trailing.Wait()
	return nil
}

// stopRunning stops a player program that still runs.
func stopRunning(running *program) {
	if running == nil {
		return
	}
	select {
	case <-running.done:
	default:
		running.stopped.Store(true)
		if err := stopProcess(running.cmd); err == nil {
			log.Info().Msg("Audio playback interrupted")
		}
	}
}

// play plays the clips in order until the player closes. The output stream stays open while clips follow each other, so the end of one
// sounds while the next one starts, and closes once what it holds sounded and no clip followed.
func (p *Player) play() {
	defer close(p.done)
	defer p.closeStream(true)
	var idle <-chan time.Time
	for {
		var c *clip
		var ok bool
		select {
		case c, ok = <-p.clips:
		case <-idle:
			idle = nil
			p.rest()
			continue
		}
		if !ok {
			return
		}
		select {
		case <-c.cut:
			p.report(c, 0, true)
			continue
		default:
		}
		idle = nil
		p.playing.Add(1)
		played, tail, cut := p.clip(c)
		p.playing.Add(-1)
		switch {
		case cut:
			select {
			case <-c.cut:
				// Cut aborted the output stream, so the next clip opens a fresh one.
				p.closeStream(true)
			default:
			}
			p.report(c, played, true)
		case tail > 0:
			p.trail(c, played, tail)
		default:
			p.report(c, played, false)
		}
		if p.stream != nil && len(p.clips) == 0 {
			idle = time.After(max(0, tail) + piece)
		}
	}
}

// rest closes the output stream nothing plays on any more. In WSL it plays a little silence first.
func (p *Player) rest() {
	if p.stream == nil {
		return
	}
	if wsl() {
		p.stream.Write(make([]int16, samplesIn(wslTrail, p.rate)))
	}
	p.closeStream(false)
}

// report tells the clip's finish how much of it sounded and whether it stopped before its end. A clip cut before its writer ended it
// learns its finish from End, so the report waits for that in the background.
func (p *Player) report(c *clip, played time.Duration, cut bool) {
	p.mu.Lock()
	finish, ended := c.finish, c.ended
	p.mu.Unlock()
	if ended {
		if finish != nil {
			finish(played, cut)
		}
		return
	}
	go func() {
		for range c.data {
		}
		p.mu.Lock()
		finish := c.finish
		p.mu.Unlock()
		if finish != nil {
			finish(played, cut)
		}
	}()
}

// trail follows a clip whose last samples, tail of them, still sound on the output stream after it ended, while the next clip plays: it
// tells the clip's progress as they sound and reports the clip once they sounded, or cut with what had sounded when Cut came first.
func (p *Player) trail(c *clip, played, tail time.Duration) {
	at := time.Now().Add(tail)
	sounded := func() time.Duration { return max(0, played-max(0, time.Until(at))) }
	p.playing.Add(1)
	p.trailing.Go(func() {
		defer p.playing.Add(-1)
		tick := time.NewTicker(piece)
		defer tick.Stop()
		end := time.NewTimer(tail)
		defer end.Stop()
		for {
			select {
			case <-c.cut:
				p.report(c, sounded(), true)
				return
			case <-end.C:
				p.tell(c, played)
				p.report(c, played, false)
				return
			case <-tick.C:
				p.tell(c, sounded())
			}
		}
	})
}

// tell tells the clip's progress how much of it has sounded, when that is more than it was told before.
func (p *Player) tell(c *clip, played time.Duration) {
	if played <= c.told {
		return
	}
	p.mu.Lock()
	progress := c.progress
	p.mu.Unlock()
	if progress == nil {
		return
	}
	c.told = played
	progress(played)
}

// clip plays one clip and returns how much of it sounded, how long its end still sounds on the output stream after it returned, and
// whether it stopped before its end.
func (p *Player) clip(c *clip) (time.Duration, time.Duration, bool) {
	if c.format == "pcm" {
		return p.pcm(c)
	}
	data, cut := collect(c, nil)
	if cut {
		return 0, 0, true
	}
	if c.format == "wav" && deviceOutput() {
		return p.wave(c, data)
	}
	played, cut := p.file(c, data, c.format, 0)
	return played, 0, cut
}

// collect reads the rest of a clip after head, and reports whether it was cut first.
func collect(c *clip, head []byte) ([]byte, bool) {
	data := head
	for {
		select {
		case chunk, ok := <-c.data:
			if !ok {
				return data, false
			}
			data = append(data, chunk...)
		case <-c.cut:
			return nil, true
		}
	}
}

// span returns how long samples of PCM at rate last.
func span(samples, rate int) time.Duration {
	return time.Duration(samples) * time.Second / time.Duration(max(1, rate))
}

// samplesIn returns how many samples at rate last d.
func samplesIn(d time.Duration, rate int) int {
	return int(d * time.Duration(max(1, rate)) / time.Second)
}

// position is how far the output stream got with a clip.
type position struct {
	rate int
	// written counts the samples of the clip the stream took, wrote is when the last write returned, and sure is how much of the clip has
	// sounded for certain, because the stream ran dry after it
	written int
	wrote   time.Time
	sure    time.Duration
	// recent keeps the last samples written, which the stream may still hold, so a stream that failed plays them again on the next one
	recent []int16
}

// audible returns how much of the clip has sounded by now: what the stream took less what it holds, which is at most its latency when
// the last write returned and drains as time passes, never more than the stream took and never less than what sounded for certain.
func (o *position) audible(latency time.Duration) time.Duration {
	if o.written == 0 {
		return o.sure
	}
	took := span(o.written, o.rate)
	return min(took, max(o.sure, took-latency+time.Since(o.wrote)))
}

// took counts samples the stream took, keeping as many of the last ones as a stream with latency may still hold.
func (o *position) took(samples []int16, latency time.Duration) {
	o.written += len(samples)
	o.wrote = time.Now()
	o.recent = append(o.recent, samples...)
	if keep := samplesIn(latency, o.rate) + 2*len(samples); len(o.recent) > 2*keep {
		o.recent = append(o.recent[:0], o.recent[len(o.recent)-keep:]...)
	}
}

// lost returns the last samples written that the stream may not have played, which a stream that failed dropped, and moves the clip back
// to the first of them, so they are written again.
func (o *position) lost(latency time.Duration) []int16 {
	heard := o.audible(latency)
	back := min(len(o.recent), max(0, o.written-samplesIn(heard, o.rate)))
	lost := slices.Clone(o.recent[len(o.recent)-back:])
	o.recent = o.recent[:len(o.recent)-back]
	o.written -= back
	o.sure = span(o.written, o.rate)
	return lost
}

// outcome is how writing samples to the output stream went.
type outcome int

const (
	// sent means the stream took every sample
	sent outcome = iota
	// stopped means the clip was cut
	stopped
	// failed means the stream failed and could not be opened again
	failed
)

// send writes samples of clip c to the output stream in pieces of 20 ms, telling the clip's progress after each. A stream that fails is
// opened again, and the samples it held but may not have played are written again first. When it cannot be opened again, send returns the
// samples still to play.
func (p *Player) send(c *clip, at *position, samples []int16) ([]int16, outcome) {
	step := max(1, samplesIn(piece, at.rate))
	for len(samples) > 0 {
		select {
		case <-c.cut:
			return nil, stopped
		default:
		}
		n := min(step, len(samples))
		dry, err := p.stream.Write(p.fading(samples[:n]))
		if err != nil {
			select {
			case <-c.cut:
				return nil, stopped
			default:
			}
			log.Warn().Msgf("PortAudio write failed, attempting stream reinit: %s", err)
			lost := at.lost(p.latency)
			samples = append(lost, samples...)
			if !p.repair() {
				return samples, failed
			}
			continue
		}
		if dry {
			// The stream ran dry before this piece, so all that was written before it has sounded.
			at.sure = span(at.written, at.rate)
		}
		at.took(samples[:n], p.latency)
		samples = samples[n:]
		p.tell(c, at.audible(p.latency))
	}
	return nil, sent
}

// fading returns samples with the fade-in that the first audio on a fresh output stream gets in WSL.
func (p *Player) fading(samples []int16) []int16 {
	if p.faded >= p.fade {
		return samples
	}
	out := slices.Clone(samples)
	for i := range out {
		if p.faded >= p.fade {
			break
		}
		out[i] = int16(float64(out[i]) * float64(p.faded) / float64(p.fade))
		p.faded++
	}
	return out
}

// pcm streams a PCM clip to the output stream as it arrives, telling the clip's progress while it plays, and plays it from a WAV file
// through a player program when the stream cannot be opened or opened again. It returns how much of the clip sounded, how long its end
// still sounds on the stream after it returned, and whether it stopped before its end.
func (p *Player) pcm(c *clip) (time.Duration, time.Duration, bool) {
	at := &position{rate: c.rate}
	var odd []byte
	opened := false
	tick := time.NewTicker(piece)
	defer tick.Stop()
	for {
		var chunk []byte
		select {
		case <-c.cut:
			return at.audible(p.latency), 0, true
		case <-tick.C:
			// The stream plays on what it holds while the next audio of the clip is still on its way.
			if opened {
				p.tell(c, at.audible(p.latency))
			}
			continue
		case got, ok := <-c.data:
			if !ok {
				if !opened {
					return 0, 0, false
				}
				took := span(at.written, at.rate)
				return took, took - at.audible(p.latency), false
			}
			chunk = got
		}
		buf := append(odd, chunk...)
		aligned := len(buf) - len(buf)%2
		odd = append([]byte(nil), buf[aligned:]...)
		if aligned == 0 {
			continue
		}
		samples := vad.Samples(buf[:aligned])
		if !opened {
			if !p.ensure(c.rate) {
				return p.spill(c, samples, odd, 0)
			}
			opened = true
		}
		switch rest, how := p.send(c, at, samples); how {
		case stopped:
			return at.audible(p.latency), 0, true
		case failed:
			return p.spill(c, rest, odd, at.sure)
		}
	}
}

// spill plays the rest of a PCM clip, samples, a trailing odd byte and what is still to come, from a WAV file through a player program
// once the output stream cannot play it, telling the clip's progress on top of before, how much of it sounded already.
func (p *Player) spill(c *clip, samples []int16, odd []byte, before time.Duration) (time.Duration, time.Duration, bool) {
	rest, cut := collect(c, append(vad.Bytes(samples), odd...))
	if cut {
		return before, 0, true
	}
	played, cut := p.file(c, speech.WAV(rest[:len(rest)-len(rest)%2], c.rate, 1, 2), "wav", before)
	return played, 0, cut
}

// wave plays a WAV clip on the output stream when it holds 16-bit PCM, and through a player program otherwise or when the stream cannot
// play it. It returns how much of the clip sounded, how long its end still sounds on the stream after it returned, and whether it stopped
// before its end.
func (p *Player) wave(c *clip, data []byte) (time.Duration, time.Duration, bool) {
	w, err := speech.ParseWave(data)
	switch {
	case len(data) == 0, err == nil && len(w.Frames) == 0:
		return 0, 0, false
	case err != nil:
		log.Debug().Msgf("Playing the WAV clip through a player program: %s", err)
	case w.Width != 2:
		log.Debug().Msgf("Playing the WAV clip through a player program: its samples are %d bits, not 16", w.Width*8)
	}
	if err != nil || w.Width != 2 || !p.ensure(w.Rate) {
		played, cut := p.file(c, data, "wav", 0)
		return played, 0, cut
	}
	at := &position{rate: w.Rate}
	switch rest, how := p.send(c, at, Mono(vad.Samples(w.Frames), w.Channels)); how {
	case stopped:
		return at.audible(p.latency), 0, true
	case failed:
		played, cut := p.file(c, speech.WAV(vad.Bytes(rest), w.Rate, 1, 2), "wav", at.sure)
		return played, 0, cut
	}
	took := span(at.written, at.rate)
	return took, took - at.audible(p.latency), false
}

// openOutput opens and starts a PortAudio output stream at rate.
func (p *Player) openOutput(rate int) (*portaudio.Stream, error) {
	pa, err := portaudio.Open()
	if err != nil {
		return nil, err
	}
	stream, err := pa.OpenOutput(portaudio.StreamParams{Device: p.device, SampleRate: float64(rate), Channels: 1})
	if err != nil {
		return nil, err
	}
	if err := stream.Start(); err != nil {
		stream.Close()
		return nil, err
	}
	return stream, nil
}

// ensure opens or reopens the output stream for rate, and reports whether PCM can stream.
func (p *Player) ensure(rate int) bool {
	if !deviceOutput() {
		return false
	}
	if p.stream != nil && p.rate == rate {
		if active, err := p.stream.Active(); err == nil && active {
			return true
		}
	}
	if p.stream == nil && p.reinit >= reinits {
		return false
	}
	p.closeStream(false)
	stream, err := p.openOutput(rate)
	if err != nil {
		log.Warn().Msgf("PortAudio output stream failed: %s", err)
		p.reinit = reinits
		return false
	}
	p.keep(stream, rate)
	return true
}

// repair opens the output stream again after a write failed.
func (p *Player) repair() bool {
	p.closeStream(true)
	if p.reinit >= reinits {
		log.Warn().Msgf("TTS: PortAudio reinit exhausted after %d attempts, falling back to tempfile for remaining sentences", reinits)
		return false
	}
	p.reinit++
	stream, err := p.openOutput(p.rate)
	if err != nil {
		log.Warn().Msgf("TTS: PortAudio stream reinit failed: %s", err)
		return false
	}
	log.Info().Msg("TTS: PortAudio output stream reinitialized after error")
	p.keep(stream, p.rate)
	return true
}

// closeStream closes the output stream, aborting it when abort is set.
func (p *Player) closeStream(abort bool) {
	if p.stream == nil {
		return
	}
	if abort {
		p.stream.Abort()
	} else {
		p.stream.Stop()
	}
	p.stream.Close()
	p.stream = nil
	p.mu.Lock()
	p.live = nil
	p.mu.Unlock()
}

// keep makes stream, just opened at rate, the output stream of the PCM clips, which Cut can abort, and reads how long a sample written to
// it takes to sound. In WSL the stream starts with a little silence and the audio after it fades in.
func (p *Player) keep(stream *portaudio.Stream, rate int) {
	p.stream, p.rate = stream, rate
	p.latency = 0
	if latency, err := stream.Latency(); err == nil {
		p.latency = latency
	}
	p.fade, p.faded = 0, 0
	p.mu.Lock()
	p.live = stream
	p.mu.Unlock()
	if wsl() {
		lead := samplesIn(wslLead, rate)
		stream.Write(make([]int16, lead))
		p.fade = lead
	}
}

// file plays a whole clip, data in format, from a temporary file through a player program, telling the clip's progress how long the
// program has played on top of before, how much of the clip sounded already. It returns how much of the clip sounded and whether it
// stopped before its end.
func (p *Player) file(c *clip, data []byte, format string, before time.Duration) (time.Duration, bool) {
	if len(data) == 0 {
		return before, false
	}
	file, err := os.CreateTemp("", "icebath-speech-*."+format)
	if err != nil {
		log.Warn().Msgf("Temp-file playback failed: %s", err)
		return before, true
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if cerr := file.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		log.Warn().Msgf("Temp-file playback failed: %s", err)
		return before, true
	}
	for _, argv := range players(file.Name()) {
		if _, ok := found(argv[0]); !ok {
			continue
		}
		played, ran, cut := p.run(c, argv, before)
		if ran || cut {
			return before + played, cut
		}
	}
	log.Warn().Msgf("No audio player available for %s", file.Name())
	return before, true
}

// run plays through one player program, telling the clip's progress how long it has played on top of before while it runs. It returns
// how long the program ran, whether it played the file to its end and whether it was cut.
func (p *Player) run(c *clip, argv []string, before time.Duration) (time.Duration, bool, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), playerTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	if p.env != nil {
		cmd.Env = p.env
	}
	proc.HideWindow(cmd)
	// The clock starts before the program does, so the time it ran is never told shorter than the program played.
	started := time.Now()
	if err := cmd.Start(); err != nil {
		log.Debug().Msgf("System player %s failed: %s", argv[0], err)
		return 0, false, false
	}
	running := &program{cmd: cmd, done: make(chan struct{})}
	p.mu.Lock()
	p.running = running
	p.mu.Unlock()
	watch, watched := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watched)
		tick := time.NewTicker(piece)
		defer tick.Stop()
		for {
			select {
			case <-c.cut:
				stopRunning(running)
				return
			case <-watch:
				return
			case <-tick.C:
				p.tell(c, before+time.Since(started))
			}
		}
	}()
	err := cmd.Wait()
	close(watch)
	<-watched
	// The progress is told for the last time before the clock is read, so no progress is ever past the time the program ran.
	ran := time.Since(started)
	close(running.done)
	p.mu.Lock()
	if p.running == running {
		p.running = nil
	}
	p.mu.Unlock()
	exit, exited := errors.AsType[*exec.ExitError](err)
	switch {
	case ctx.Err() != nil:
		log.Warn().Msgf("System player %s timed out, killing process", argv[0])
	case err == nil:
		return ran, true, false
	case running.stopped.Load():
	case exited:
		log.Debug().Msgf("System player %s exited with code %d, trying next", argv[0], proc.ExitCode(exit.ProcessState))
	default:
		log.Debug().Msgf("System player %s failed: %s", argv[0], err)
	}
	return ran, false, running.stopped.Load()
}
