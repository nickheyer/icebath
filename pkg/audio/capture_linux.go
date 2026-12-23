package audio

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/vad"
)

// permission tells how to let icebath use the microphone on Linux.
func permission() string {
	return "Check that a microphone is connected and that your user may use the sound devices, for example as a member of the audio group."
}

// termux records through termux-microphone-record, which writes an AAC file and tells nothing until it stops, so its blocks arrive
// when Stop is called.
type termux struct {
	mu      sync.Mutex
	active  bool
	dir     string
	path    string
	started time.Time
	blocks  chan []int16
	err     error
}

// TermuxMicrophone returns a capture that records through Termux:API. It is not live: the recording is decoded with ffmpeg and
// delivered when the capture stops.
func TermuxMicrophone() Capture {
	return &termux{}
}

func (t *termux) Live() bool { return false }

func (t *termux) Err() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}

func (t *termux) Start(ctx context.Context) (<-chan []int16, error) {
	mic := termuxMic()
	if mic == "" {
		return nil, errors.New("Recording on Termux needs the termux-api package and the Termux:API app. Run pkg install termux-api, " +
			"then install or update the Termux:API app for Android.")
	}
	if !termuxApp() {
		return nil, errors.New("Recording on Termux needs the Termux:API app for Android. Install or update it.")
	}
	t.mu.Lock()
	if t.active {
		blocks := t.blocks
		t.mu.Unlock()
		return blocks, nil
	}
	t.mu.Unlock()
	dir, err := os.MkdirTemp("", "icebath-recording-")
	if err != nil {
		return nil, fmt.Errorf("Could not create the recordings folder: %s.", strings.TrimSuffix(err.Error(), "."))
	}
	path := filepath.Join(dir, "recording.aac")
	argv := []string{mic, "-f", path, "-l", "0", "-e", "aac", "-r", strconv.Itoa(Rate), "-c", "1"}
	if out, err := output(argv, 15*time.Second); err != nil {
		os.RemoveAll(dir)
		detail := ""
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			detail = strings.TrimSpace(strings.ToValidUTF8(string(exit.Stderr), "�"))
		}
		detail = cmp.Or(detail, strings.TrimSpace(strings.ToValidUTF8(string(out), "�")), err.Error())
		return nil, fmt.Errorf("Could not start the Termux microphone: %s.", strings.TrimSuffix(detail, "."))
	}
	blocks := make(chan []int16, captureQueue)
	t.mu.Lock()
	t.active, t.dir, t.path, t.started, t.blocks, t.err = true, dir, path, time.Now(), blocks, nil
	t.mu.Unlock()
	log.Info().Msg("Termux voice recording started")
	go func() {
		<-ctx.Done()
		t.cancel()
	}()
	return blocks, nil
}

// halt stops termux-microphone-record, failing only when the command could not run.
func (t *termux) halt() error {
	mic := termuxMic()
	if mic == "" {
		return nil
	}
	if _, err := output([]string{mic, "-q"}, 15*time.Second); err != nil {
		if _, exited := errors.AsType[*exec.ExitError](err); !exited {
			return err
		}
	}
	return nil
}

// reset ends the recording state and returns what it was.
func (t *termux) reset() (bool, string, string, time.Time, chan []int16) {
	t.mu.Lock()
	defer t.mu.Unlock()
	active, dir, path, started, blocks := t.active, t.dir, t.path, t.started, t.blocks
	t.active, t.dir, t.path, t.blocks = false, "", "", nil
	return active, dir, path, started, blocks
}

// Stop ends the recording and decodes it, then delivers its blocks in the background and closes the channel, so the reader of the
// channel may call Stop itself. A recording shorter than 300 ms or with no audio is dropped.
func (t *termux) Stop() error {
	active, dir, path, started, blocks := t.reset()
	if !active {
		return nil
	}
	defer os.RemoveAll(dir)
	if err := t.halt(); err != nil {
		close(blocks)
		err = fmt.Errorf("Could not stop the Termux microphone: %s.", strings.TrimSuffix(err.Error(), "."))
		t.fail(err)
		return err
	}
	if time.Since(started) < 300*time.Millisecond {
		close(blocks)
		return nil
	}
	samples, err := decodeFile(path)
	if err != nil {
		close(blocks)
		t.fail(err)
		return err
	}
	log.Info().Msgf("Termux voice recording stopped: %d samples", len(samples))
	go func() {
		defer close(blocks)
		for start := 0; start < len(samples); start += vad.Frame {
			blocks <- samples[start:min(start+vad.Frame, len(samples))]
		}
	}()
	return nil
}

// cancel ends the recording and drops it.
func (t *termux) cancel() {
	active, dir, _, _, blocks := t.reset()
	if !active {
		return
	}
	t.halt()
	os.RemoveAll(dir)
	close(blocks)
	log.Info().Msg("Termux voice recording cancelled")
}

// fail records why the capture ended.
func (t *termux) fail(err error) {
	t.mu.Lock()
	t.err = err
	t.mu.Unlock()
}

// decodeFile turns an audio file into 16-bit mono samples at Rate with ffmpeg. An empty or missing recording gives no samples.
func decodeFile(path string) ([]int16, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		return nil, nil
	}
	ffmpeg, ok := found("ffmpeg")
	if !ok {
		return nil, errors.New("Termux recordings are read with ffmpeg. Install it with pkg install ffmpeg.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := proc.Helper(ctx, Env(), ffmpeg, "-nostdin", "-loglevel", "error", "-i", path, "-f", "s16le", "-ac", "1", "-ar",
		strconv.Itoa(Rate), "-")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("Could not read the recording: %s.", strings.TrimSuffix(cmp.Or(strings.TrimSpace(stderr.String()), err.Error()), "."))
	}
	return vad.Samples(out), nil
}
