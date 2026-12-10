package voice

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"math"
	mrand "math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/portaudio"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// player manages local audio output, playback concurrency, and active playback processes.
type player struct {
	speech *speech.Speech
	mu     sync.Mutex
	active int
	proc   *program
	volume func() float64
	// Channel closed to stop thinking tones
	thinking chan struct{}
}

// program tracks a running external audio player process.
type program struct {
	cmd     *exec.Cmd
	done    chan struct{}
	stopped atomic.Bool
}

// mark increments or decrements the active playback count.
func (p *player) mark(active bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if active {
		p.active++
	} else {
		p.active = max(0, p.active-1)
	}
}

// sounding reports whether any audio playback is active.
func (p *player) sounding() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.active > 0
}

// macOS prompts for microphone permission when PortAudio opens output, so speech plays via afplay instead.
func deviceOutput() bool { return runtime.GOOS != "darwin" }

func samplesOf(pcm []byte) []int16 {
	out := make([]int16, len(pcm)/2)
	for i := range out {
		out[i] = int16(binary.LittleEndian.Uint16(pcm[2*i:]))
	}
	return out
}

// playAndWait plays PCM samples via PortAudio until the stream finishes or times out.
func playAndWait(pa portaudio.Audio, data []int16, rate int, timeout time.Duration, block int) error {
	if err := pa.Play(data, float64(rate), block); err != nil {
		return err
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		stream, err := pa.Playback()
		// Stream closed or preempted by Cut; treat as interrupted playback rather than an error
		if errors.Is(err, portaudio.ErrNoPlayback) {
			return errCut
		}
		if err != nil {
			return err
		}
		active, err := stream.Active()
		if errors.Is(err, portaudio.ErrClosed) {
			return errCut
		}
		if err != nil {
			return err
		}
		if !active {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	pa.Stop()
	return nil
}

// errCut indicates playback was stopped before finishing.
var errCut = errors.New("playback stopped")

// linspace returns n evenly spaced values between start and stop.
func linspace(start, stop float64, n int, end bool) []float64 {
	out := make([]float64, max(n, 0))
	div := n
	if end {
		div = n - 1
	}
	if div <= 0 {
		if n > 0 {
			out[0] = start
		}
		return out
	}
	delta := stop - start
	step := delta / float64(div)
	for i := range out {
		if step == 0 && delta != 0 {
			out[i] = start + float64(i)/float64(div)*delta
		} else {
			out[i] = start + float64(i)*step
		}
	}
	if end {
		out[n-1] = stop
	}
	return out
}

// beeps synthesizes count sine-wave tones with 60 ms gaps.
func beeps(frequency int, duration float64, count int, volume float64) []int16 {
	rate := float64(sampleRate)
	n := int(rate * duration)
	gap := make([]int16, int(rate*0.06))
	var out []int16
	for i := range count {
		t := linspace(0, duration, n, false)
		tone := make([]float64, len(t))
		for j, v := range t {
			tone[j] = math.Sin(2 * math.Pi * float64(frequency) * v)
		}
		fade := min(int(rate*0.01), n/4)
		up, down := linspace(0, 1, fade, true), linspace(1, 0, fade, true)
		for j := range min(len(tone), len(up)) {
			tone[j] *= up[j]
		}
		tail := tone[len(tone)-fade:]
		for j := range min(len(tail), len(down)) {
			tail[j] *= down[j]
		}
		for _, v := range tone {
			out = append(out, int16(v*volume*32767))
		}
		if i < count-1 {
			out = append(out, gap...)
		}
	}
	return out
}

// throughFile writes mono PCM to a temporary WAV file and plays it via system players.
func (p *player) throughFile(data []int16, rate int) {
	file, err := os.CreateTemp("", "icebath-tone-*.wav")
	if err != nil {
		log.Debug().Msgf("Tone tempfile playback failed: %s", err)
		return
	}
	defer os.Remove(file.Name())
	_, err = file.Write(speech.WAV(speech.PCMBytes(data), rate, channels, sampleBits))
	if cerr := file.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		log.Debug().Msgf("Tone tempfile playback failed: %s", err)
		return
	}
	p.Play(file.Name())
}

// beep plays count notification tones.
func (p *player) beep(frequency int, duration float64, count int) {
	if count <= 0 {
		return
	}
	data := beeps(frequency, duration, count, p.volume())
	if !deviceOutput() {
		p.throughFile(data, sampleRate)
		return
	}
	pa, err := audio()
	if err != nil {
		if !unloadable(err) && !missingLibrary(err) {
			log.Debug().Msgf("Beep playback failed: %s", err)
		}
		return
	}
	if err := playAndWait(pa, data, sampleRate, 2*time.Second, 0); err != nil {
		log.Debug().Msgf("Beep playback failed: %s", err)
	}
}

// blip synthesizes a short descending tone for thinking feedback.
func (p *player) blip(frequency float64) []int16 {
	rate := float64(sampleRate)
	duration := 0.16
	n := int(rate * duration)
	t := linspace(0, duration, n, false)
	glide := linspace(1.0, 0.72, n, true)
	cumulative := 0.0
	tone := make([]float64, n)
	for i := range tone {
		cumulative += frequency * glide[i]
		phase := 2 * math.Pi * cumulative / rate
		tone[i] = 0.8*math.Sin(phase) + 0.2*math.Sin(phase/2.0)
	}
	attack := int(0.02 * rate)
	ramp := linspace(0, 1, attack, true)
	volume := p.volume() * 0.5
	out := make([]int16, n)
	for i := range out {
		env := 1.0
		if i < len(ramp) {
			env = ramp[i]
		}
		env *= math.Exp(-t[i] * 14.0)
		out[i] = int16(tone[i] * env * volume * 32767)
	}
	return out
}

// think plays periodic thinking tones while allowed returns true (disabled on macOS).
func (p *player) think(allowed func() bool) {
	p.mu.Lock()
	if p.thinking != nil {
		p.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	p.thinking = stop
	p.mu.Unlock()
	if !deviceOutput() {
		return
	}
	go func() {
		pa, err := audio()
		if err != nil {
			if !unloadable(err) && !missingLibrary(err) {
				log.Error().Msgf("Thinking sound could not open audio output: %s", err)
			}
			return
		}
		blips := [][]int16{p.blip(392.0), p.blip(329.6)}
		played := 0
		for {
			select {
			case <-stop:
				return
			default:
			}
			if allowed == nil || allowed() {
				blip := blips[played%len(blips)]
				played++
				if err := pa.Play(blip, sampleRate, 0); err != nil {
					log.Debug().Msgf("Thinking sound blip failed: %s", err)
					return
				}
				select {
				case <-stop:
					pa.Stop()
					return
				case <-time.After(time.Duration(len(blip))*time.Second/sampleRate + 20*time.Millisecond):
				}
				pa.Stop()
			}
			select {
			case <-stop:
				return
			case <-time.After(800*time.Millisecond + mrand.N(400*time.Millisecond)):
			}
		}
	}()
}

// quiet stops any active thinking tones.
func (p *player) quiet() {
	p.mu.Lock()
	stop := p.thinking
	p.thinking = nil
	p.mu.Unlock()
	if stop != nil {
		close(stop)
	}
}

// Stop terminates any running player process and cuts PortAudio output immediately without blocking.
func (p *player) Stop() {
	p.mu.Lock()
	running := p.proc
	p.proc = nil
	p.mu.Unlock()
	if running != nil {
		select {
		case <-running.done:
		default:
			running.stopped.Store(true)
			var err error
			if runtime.GOOS == "windows" {
				err = running.cmd.Process.Kill()
			} else {
				err = running.cmd.Process.Signal(syscall.SIGTERM)
			}
			if err == nil {
				log.Info().Msg("Audio playback interrupted")
			}
		}
	}
	portaudio.Cut()
}

// Play plays an audio file via PortAudio (for WAV) or system players until one succeeds or playback is stopped.
func (p *player) Play(path string) bool {
	p.mark(true)
	defer p.mark(false)
	if !fsx.IsFile(path) {
		log.Warn().Msgf("Audio file not found: %s", path)
		return false
	}
	if strings.HasSuffix(strings.ToLower(path), ".wav") && deviceOutput() {
		played, stopped := p.wave(path)
		if played {
			return true
		}
		// Do not fall back to another player if playback was intentionally stopped
		if stopped {
			return false
		}
	}
	for _, argv := range p.players(path) {
		if _, ok := found(argv[0]); !ok {
			continue
		}
		played, stopped := p.run(argv)
		if played {
			return true
		}
		if stopped {
			return false
		}
	}
	log.Warn().Msgf("No audio player available for %s", path)
	return false
}

// wave plays a WAV file through PortAudio, adding fade-in and padding on WSL. Returns whether playback finished and whether it was stopped.
func (p *player) wave(path string) (played, stopped bool) {
	pa, err := audio()
	if err != nil {
		if !unloadable(err) && !missingLibrary(err) {
			log.Debug().Msgf("PortAudio playback failed: %s", err)
		}
		return false, false
	}
	w, err := speech.ReadWave(path)
	switch {
	case err != nil:
		if _, missing := errors.AsType[*fs.PathError](err); !missing {
			log.Debug().Msgf("PortAudio playback failed: %s", err)
		}
		return false, false
	case len(w.Frames)%2 != 0:
		log.Debug().Msg("PortAudio playback failed: PCM data ends in a partial 16-bit sample")
		return false, false
	case w.Rate <= 0:
		log.Debug().Msgf("PortAudio playback failed: WAV sample rate %d is not positive", w.Rate)
		return false, false
	}
	data, rate, block := samplesOf(w.Frames), w.Rate, 0
	if wsl() {
		fade := linspace(0, 1, int(0.1*float64(rate)), true)
		for i := range min(len(data), len(fade)) {
			data[i] = int16(float64(data[i]) * fade[i])
		}
		padded := make([]int16, int(0.1*float64(rate)), int(0.15*float64(rate))+len(data))
		data = append(append(padded, data...), make([]int16, int(0.05*float64(rate)))...)
		block = 4096
	}
	err = playAndWait(pa, data, rate, time.Duration(len(data))*time.Second/time.Duration(rate)+2*time.Second, block)
	switch {
	case errors.Is(err, errCut):
		return false, true
	case err != nil:
		log.Debug().Msgf("PortAudio playback failed: %s", err)
		return false, false
	}
	return true, false
}

// wslPlayer builds a shell command that plays audio on Windows via ffmpeg and PowerShell.
func wslPlayer(path string) []string {
	if !wslPowershell() {
		return nil
	}
	text := func(argv ...string) string {
		out, err := output(argv, 3*time.Second)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(strings.ToValidUTF8(string(out), "�"))
	}
	winTemp := text("cmd.exe", "/c", "echo %TEMP%")
	if winTemp == "" {
		return nil
	}
	linuxTemp := text("wslpath", "-u", winTemp)
	if linuxTemp == "" {
		return nil
	}
	wav := filepath.Join(linuxTemp, "icebath-tts-"+strs.Random(4)+".wav")
	winWAV := text("wslpath", "-w", wav)
	if winWAV == "" {
		return nil
	}
	script := fmt.Sprintf("(New-Object Media.SoundPlayer '%s').PlaySync()", strings.ReplaceAll(winWAV, "'", "''"))
	play := strs.Quote("ffmpeg", "-i", path, "-f", "wav", wav, "-loglevel", "quiet", "-y") + " && " + strs.Quote("powershell.exe", "-NoProfile", "-Command", script)
	return []string{proc.Shell(), "-c", fmt.Sprintf("( %s ); rc=$?; %s; exit $rc", play, strs.Quote("rm", "-f", wav))}
}

// players returns candidate external player commands in priority order.
func (p *player) players(path string) [][]string {
	var out [][]string
	if runtime.GOOS == "darwin" {
		out = append(out, []string{"afplay", path})
	}
	if proc.Termux() {
		out = append(out, []string{"play-audio", path}, []string{"mpv", "--no-video", "--really-quiet", path})
	}
	if runtime.GOOS == "linux" {
		if ps := wslPlayer(path); ps != nil {
			out = append(out, ps)
		}
	}
	out = append(out, []string{"ffplay", "-nodisp", "-autoexit", "-loglevel", "quiet", path})
	if runtime.GOOS == "linux" {
		out = append(out, []string{"aplay", "-q", path})
	}
	return out
}

// run executes a system player command and returns whether it succeeded and whether it was stopped.
func (p *player) run(argv []string) (bool, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = p.speech.Local().Environ(nil)
	proc.HideWindow(cmd)
	if err := cmd.Start(); err != nil {
		log.Debug().Msgf("System player %s failed: %s", argv[0], err)
		return false, false
	}
	running := &program{cmd: cmd, done: make(chan struct{})}
	p.mu.Lock()
	p.proc = running
	p.mu.Unlock()
	err := cmd.Wait()
	close(running.done)
	p.mu.Lock()
	if p.proc == running {
		p.proc = nil
	}
	p.mu.Unlock()
	exit, exited := errors.AsType[*exec.ExitError](err)
	switch {
	case ctx.Err() != nil:
		log.Warn().Msgf("System player %s timed out, killing process", argv[0])
	case err == nil:
		return true, false
	case running.stopped.Load():
	case exited:
		log.Debug().Msgf("System player %s exited with code %d, trying next", argv[0], proc.ExitCode(exit.ProcessState))
	default:
		log.Debug().Msgf("System player %s failed: %s", argv[0], err)
	}
	return false, running.stopped.Load()
}
