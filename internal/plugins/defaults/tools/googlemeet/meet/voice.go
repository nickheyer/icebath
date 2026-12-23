package meet

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	meetconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
)

// Maximum audio payload bytes passed to the page per evaluation.
const pageChunk = 48 << 10

// Sample rate in Hz for decoded audio played into virtual devices.
const deviceRate = "24000"

// Manages speech synthesis and playback for an active call.
type voice struct {
	job   *speech.Job
	route string
	page  *page
	// Virtual microphone bridge; nil when using page audio routing.
	bridge *bridge
	ffmpeg string
	mu     sync.Mutex
	// Cancels active synthesis and kills device playback processes.
	cancel  context.CancelFunc
	players []*exec.Cmd
	busy    atomic.Bool
	// Trailing odd PCM byte buffered until the next chunk.
	carry []byte
}

// Resolves the voice routing mode, preferring a virtual device in auto mode when available.
func routeOf(ctx context.Context, setting string) string {
	switch setting {
	case meetconfig.Page:
		return meetconfig.Page
	case meetconfig.Device:
		return meetconfig.Device
	}
	if DeviceMissing(ctx) == "" {
		return meetconfig.Device
	}
	return meetconfig.Page
}

// Synthesizes text and streams audio to the call until finished or interrupted.
func (v *voice) say(ctx context.Context, text string) error {
	ctx, cancel := context.WithCancel(ctx)
	v.mu.Lock()
	v.cancel = cancel
	v.mu.Unlock()
	defer cancel()
	v.busy.Store(true)
	defer v.busy.Store(false)
	format, rate := "", 0
	var feed io.WriteCloser
	var player *exec.Cmd
	finish := func() error {
		if feed == nil {
			return nil
		}
		feed.Close()
		err := player.Wait()
		feed, player = nil, nil
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	sink := speech.Sink{
		Clip: func(kind string, at int) error {
			if err := finish(); err != nil {
				return err
			}
			format, rate, v.carry = kind, at, nil
			if v.route != meetconfig.Device {
				return nil
			}
			var err error
			player, feed, err = v.player(ctx, kind, at)
			return err
		},
		Data: func(data []byte) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if v.route == meetconfig.Device {
				if feed == nil {
					return errors.New("Audio device player is not running.")
				}
				_, err := feed.Write(data)
				return err
			}
			return v.toPage(format, rate, data)
		},
	}
	err := v.job.Speak(ctx, text, true, sink)
	if err == nil {
		err = finish()
	} else {
		finish()
	}
	if ctx.Err() != nil {
		return nil
	}
	if err != nil {
		return err
	}
	// Wait for queued browser WebAudio playback to finish before marking idle.
	for v.route != meetconfig.Device && v.page.probe("window.__icebathVoice ? window.__icebathVoice.busy() : false") {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(200 * time.Millisecond):
		}
	}
	return nil
}

// Streams PCM chunks or encoded audio clips into the browser WebAudio override.
func (v *voice) toPage(format string, rate int, data []byte) error {
	if format != "pcm" {
		_, err := v.page.evaluate("window.__icebathVoice.clip(" + strconv.Quote(base64.StdEncoding.EncodeToString(data)) + ")")
		return err
	}
	// Buffer a trailing odd byte so 16-bit PCM frames stay aligned.
	data = append(v.carry, data...)
	v.carry = nil
	if len(data)%2 != 0 {
		v.carry = []byte{data[len(data)-1]}
		data = data[:len(data)-1]
	}
	for start := 0; start < len(data); start += pageChunk {
		end := min(start+pageChunk, len(data))
		if _, err := v.page.evaluate(fmt.Sprintf("window.__icebathVoice.pcm(%d, %s)", max(rate, 8000),
			strconv.Quote(base64.StdEncoding.EncodeToString(data[start:end])))); err != nil {
			return err
		}
	}
	return nil
}

// Spawns the platform audio pipeline (paplay/ffmpeg on Linux, ffmpeg/AudioToolbox on macOS) for virtual device playback.
func (v *voice) player(ctx context.Context, format string, rate int) (*exec.Cmd, io.WriteCloser, error) {
	var steps []*exec.Cmd
	pcmRate := deviceRate
	if format == "pcm" && rate > 0 {
		pcmRate = strconv.Itoa(rate)
	}
	switch runtime.GOOS {
	case "linux":
		play := exec.CommandContext(ctx, "paplay", "--raw", "--rate="+pcmRate, "--format=s16le", "--channels=1", "--device="+v.bridge.sink, "-")
		if format == "pcm" {
			steps = []*exec.Cmd{play}
		} else {
			if v.ffmpeg == "" {
				return nil, nil, errors.New("ffmpeg is required for virtual audio device playback, but is not installed.")
			}
			decode := exec.CommandContext(ctx, v.ffmpeg, "-hide_banner", "-loglevel", "error", "-i", "-", "-f", "s16le", "-ar", deviceRate, "-ac",
				"1", "-")
			steps = []*exec.Cmd{decode, play}
		}
	case "darwin":
		if v.ffmpeg == "" {
			return nil, nil, errors.New("ffmpeg is required for BlackHole audio playback, but is not installed.")
		}
		input := []string{"-i", "-"}
		if format == "pcm" {
			input = []string{"-f", "s16le", "-ar", pcmRate, "-ac", "1", "-i", "-"}
		}
		args := append([]string{"-hide_banner", "-loglevel", "error"}, input...)
		args = append(args, "-f", "audiotoolbox", "-audio_device_index", deviceIndex(ctx, v.ffmpeg, v.bridge.sink), "-")
		steps = []*exec.Cmd{exec.CommandContext(ctx, v.ffmpeg, args...)}
	default:
		return nil, nil, errors.New("Virtual microphones are only supported on Linux and macOS.")
	}
	feed, err := steps[0].StdinPipe()
	if err != nil {
		return nil, nil, err
	}
	if len(steps) == 2 {
		piped, err := steps[0].StdoutPipe()
		if err != nil {
			return nil, nil, err
		}
		steps[1].Stdin = piped
		if err := steps[1].Start(); err != nil {
			return nil, nil, err
		}
	}
	if err := steps[0].Start(); err != nil {
		// Clean up the already-started downstream player if the decoder failed to start.
		if len(steps) == 2 {
			steps[1].Process.Kill()
			steps[1].Wait()
		}
		return nil, nil, err
	}
	v.mu.Lock()
	v.players = steps
	v.mu.Unlock()
	last := steps[len(steps)-1]
	if len(steps) == 2 {
		return last, &chained{WriteCloser: feed, first: steps[0]}, nil
	}
	return last, feed, nil
}

// Wraps a two-stage pipeline stdin pipe so Close waits for the upstream process.
type chained struct {
	io.WriteCloser
	first *exec.Cmd
}

func (c *chained) Close() error {
	err := c.WriteCloser.Close()
	c.first.Wait()
	return err
}

// Interrupts active speech synthesis and audio playback.
func (v *voice) stop() {
	v.mu.Lock()
	cancel, players := v.cancel, v.players
	v.players = nil
	v.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	for _, player := range players {
		if player.Process != nil {
			player.Process.Kill()
		}
	}
	if v.route != meetconfig.Device && v.page != nil {
		v.page.evaluate("window.__icebathVoice && window.__icebathVoice.stop()")
	}
}
