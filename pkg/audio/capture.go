package audio

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/speech/portaudio"
	"github.com/lotekrelay/icebath/v2/pkg/vad"
)

// Capture records from a microphone of this computer.
type Capture interface {
	// Start opens the microphone and returns the blocks it hears, 16-bit mono at Rate in pieces of any length. The channel closes when
	// Stop is called, ctx ends, or the microphone fails, and Err then says why it failed.
	Start(ctx context.Context) (<-chan []int16, error)
	// Stop closes the microphone. Blocks it still holds are delivered before the channel closes.
	Stop() error
	// Live reports whether blocks arrive while the user speaks. A capture that is not live delivers the whole recording when it stops.
	Live() bool
	// Err returns why the capture ended on its own, or nil.
	Err() error
}

// captureQueue is the number of blocks a capture holds for a slow reader before it drops the oldest.
const captureQueue = 256

// stallLimit is how long an open microphone may deliver nothing before the capture counts it as failed.
const stallLimit = 3 * time.Second

// closeWait bounds how long closing a PortAudio stream may take before the capture goes on without it.
const closeWait = 3 * time.Second

// microphone records through PortAudio callbacks at the device's own rate and resamples to Rate.
type microphone struct {
	selector any

	mu       sync.Mutex
	stream   *portaudio.Stream
	blocks   chan []int16
	resample *speech.Resampler
	active   bool
	heard    time.Time
	err      error
	stop     chan struct{}
	closed   bool
}

// Microphone returns a capture of the microphone selector names: nil for the system default, an index, or a name that the device's
// "name, host API" contains word by word.
func Microphone(selector any) Capture {
	return &microphone{selector: selector}
}

// OpenMicrophone returns the capture this computer records with: PortAudio when it starts, else Termux:API, else an error that says
// how to make recording work.
func OpenMicrophone(selector any) (Capture, error) {
	if Loads() {
		return Microphone(selector), nil
	}
	if TermuxCapture() {
		return TermuxMicrophone(), nil
	}
	if p := CaptureMissing(); p != nil {
		return nil, errors.New(p.Sentence())
	}
	return nil, errors.New("No microphone can record on this computer.")
}

func (m *microphone) Live() bool { return true }

func (m *microphone) Err() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.err
}

// rate returns the default sample rate of the selected input device, or Rate when it reports none.
func (m *microphone) rate(pa portaudio.Audio) int {
	if info, err := pa.Device(m.selector, portaudio.Input); err == nil && info.DefaultSampleRate > 0 && !math.IsInf(info.DefaultSampleRate, 1) {
		return int(math.RoundToEven(info.DefaultSampleRate))
	}
	return Rate
}

func (m *microphone) Start(ctx context.Context) (<-chan []int16, error) {
	pa, err := portaudio.Open()
	switch {
	case err == nil:
	case MissingLibrary(err):
		return nil, errors.New(PortAudioProblem().Sentence())
	case Unloadable(err):
		return nil, errors.New(CaptureProblem(err).Sentence())
	default:
		return nil, fmt.Errorf("Could not start the sound system: %s.", strings.TrimSuffix(err.Error(), "."))
	}
	m.mu.Lock()
	if m.active {
		blocks := m.blocks
		m.mu.Unlock()
		return blocks, nil
	}
	m.mu.Unlock()
	rate := m.rate(pa)
	var opened *portaudio.Stream
	for attempt := range 2 {
		if opened, err = pa.OpenInput(portaudio.StreamParams{Device: m.selector, SampleRate: float64(rate), Channels: 1}, m.block); err == nil {
			if err = opened.Start(); err == nil {
				break
			}
			opened.Close()
		}
		opened = nil
		if attempt > 0 || !strings.Contains(strings.ToLower(err.Error()), "timed out") {
			return nil, fmt.Errorf("Could not open the microphone: %s. %s", strings.TrimSuffix(err.Error(), "."), permission())
		}
		log.Info().Msg("Audio input stream start timed out, retrying once")
	}
	blocks, stop := make(chan []int16, captureQueue), make(chan struct{})
	m.mu.Lock()
	m.stream, m.blocks, m.stop, m.resample = opened, blocks, stop, speech.NewResampler(rate, Rate)
	m.active, m.closed, m.err, m.heard = true, false, nil, time.Now()
	m.mu.Unlock()
	log.Info().Msgf("Voice recording started (rate=%d, channels=1)", rate)
	go m.watch(ctx, stop)
	return blocks, nil
}

// watch stops the capture when ctx ends, and fails it when the open microphone delivers nothing for stallLimit.
func (m *microphone) watch(ctx context.Context, stop chan struct{}) {
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			m.Stop()
			return
		case <-tick.C:
			m.mu.Lock()
			stalled := m.active && time.Since(m.heard) > stallLimit
			if stalled {
				m.err = errors.New("The microphone stopped delivering audio.")
			}
			m.mu.Unlock()
			if stalled {
				log.Warn().Msg("Voice recording: the microphone stopped delivering audio")
				m.Stop()
				return
			}
		}
	}
}

// block is the PortAudio capture callback: it resamples the block and queues it without ever waiting, dropping the oldest block when
// the reader falls behind.
func (m *microphone) block(data []int16, _ int, status portaudio.CallbackFlags) portaudio.CallbackResult {
	if status != 0 {
		log.Debug().Msgf("PortAudio input status: %s", status)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.active {
		return portaudio.Continue
	}
	m.heard = time.Now()
	if len(data) == 0 {
		return portaudio.Continue
	}
	samples := vad.Samples(m.resample.Resample(vad.Bytes(data)))
	if len(samples) == 0 {
		return portaudio.Continue
	}
	select {
	case m.blocks <- samples:
	default:
		select {
		case <-m.blocks:
		default:
		}
		select {
		case m.blocks <- samples:
		default:
		}
	}
	return portaudio.Continue
}

// Stop closes the stream, waiting at most closeWait for PortAudio, and closes the channel.
func (m *microphone) Stop() error {
	m.mu.Lock()
	if m.closed || !m.active {
		m.mu.Unlock()
		return nil
	}
	m.closed, m.active = true, false
	stream, blocks, stop := m.stream, m.blocks, m.stop
	m.stream = nil
	m.mu.Unlock()
	if stop != nil {
		close(stop)
	}
	if stream != nil {
		done := make(chan struct{})
		go func() {
			defer close(done)
			stream.Stop()
			stream.Close()
		}()
		select {
		case <-done:
		case <-time.After(closeWait):
			log.Warn().Msgf("Closing audio stream timed out after %.1fs, continuing", closeWait.Seconds())
		}
	}
	if blocks != nil {
		m.mu.Lock()
		close(blocks)
		m.mu.Unlock()
	}
	log.Info().Msg("Voice recording stopped")
	return nil
}
