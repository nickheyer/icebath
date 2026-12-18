// Package portaudio provides a pure-Go runtime binding to PortAudio for 16-bit audio I/O.
package portaudio

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/speech/native"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Direction specifies audio flow through a device or stream.
type Direction uint8

const (
	Input Direction = iota + 1
	Output
)

func (d Direction) String() string {
	switch d {
	case Input:
		return "input"
	case Output:
		return "output"
	}
	return "direction " + strconv.Itoa(int(d))
}

// Device describes an audio device reported by PortAudio.
type Device struct {
	Name                     string
	Index                    int
	HostAPI                  int
	MaxInputChannels         int
	MaxOutputChannels        int
	DefaultHighInputLatency  time.Duration
	DefaultHighOutputLatency time.Duration
	DefaultSampleRate        float64
}

func (d Device) channels(dir Direction) int {
	if dir == Input {
		return d.MaxInputChannels
	}
	return d.MaxOutputChannels
}

// HostAPI describes a PortAudio host API such as ALSA, Core Audio, or WASAPI.
type HostAPI struct {
	Name string
}

// ErrUnsupported indicates PortAudio cannot be loaded on this platform.
var ErrUnsupported error = unsupported{}

// unsupported is the type of ErrUnsupported. It wraps native.ErrUnsupported.
type unsupported struct{}

func (unsupported) Error() string { return "cannot load PortAudio: " + native.ErrUnsupported.Error() }

func (unsupported) Unwrap() error { return native.ErrUnsupported }

// ErrClosed indicates an operation on a closed stream.
var ErrClosed = errors.New("portaudio stream is closed")

// ErrNoPlayback indicates Playback was called before any Play call.
var ErrNoPlayback = errors.New("no portaudio playback started")

// ErrChannelMismatch indicates audio data length is not a multiple of the stream channel count.
var ErrChannelMismatch = errors.New("audio data does not match the stream's channel count")

var errNoLibrary = errors.New("PortAudio is not installed")

// LibraryError reports a failure to load or bind PortAudio.
type LibraryError struct{ Err error }

func (e *LibraryError) Error() string {
	switch {
	case e.Err == nil:
		return "cannot load PortAudio"
	case errors.Is(e.Err, errNoLibrary):
		return e.Err.Error()
	}
	return "cannot load PortAudio: " + e.Err.Error()
}

func (e *LibraryError) Unwrap() error { return e.Err }

// Error reports a failed PortAudio call with optional host API error details.
type Error struct {
	Op       string
	Code     int
	Text     string
	HostAPI  string
	HostCode int
	HostText string
}

func (e *Error) Error() string {
	var b strings.Builder
	if e.Op != "" {
		b.WriteString(e.Op)
		b.WriteString(": ")
	}
	b.WriteString(e.Text)
	if e.Code != 0 {
		b.WriteString(" (PortAudio error ")
		b.WriteString(strconv.Itoa(e.Code))
		b.WriteByte(')')
	}
	if e.HostAPI != "" || e.HostCode != 0 || e.HostText != "" {
		fmt.Fprintf(&b, ": %s error %d: %s", cmp.Or(e.HostAPI, "host API"), e.HostCode, e.HostText)
	}
	return b.String()
}

// DeviceError reports an unmatched or ambiguous audio device selector.
type DeviceError struct {
	Selector  any
	Direction Direction
	Matches   []string
}

func (e *DeviceError) Error() string {
	if len(e.Matches) > 0 {
		return fmt.Sprintf("%d %s devices match %q; specify an exact name:\n%s", len(e.Matches), e.Direction, fmt.Sprint(e.Selector),
			strings.Join(e.Matches, "\n"))
	}
	switch sel := e.Selector.(type) {
	case nil:
		return "no default " + e.Direction.String() + " device"
	case int:
		return fmt.Sprintf("no %s device at index %d", e.Direction, sel)
	}
	return fmt.Sprintf("no %s device named %q", e.Direction, fmt.Sprint(e.Selector))
}

// check converts a negative PortAudio status code into an Error with host details.
func check(code int32, op string) error {
	if code >= 0 {
		return nil
	}
	err := &Error{Op: op, Code: int(code), Text: native.Text(paGetErrorText(code))}
	if code == paUnanticipatedHostError {
		if info := paGetLastHostErrorInfo(); info != nil {
			err.HostCode, err.HostText = int(info.errorCode), native.Text(info.errorText)
			if api, qerr := hostAPI(int(paHostApiTypeIdToHostApiIndex(info.hostAPIType))); qerr == nil {
				err.HostAPI = api.Name
			}
		}
	}
	return err
}

// Audio provides access to PortAudio devices and streams.
type Audio struct{}

var (
	loadMu      sync.Mutex
	library     *native.Library
	initialized bool
)

// Load loads and binds PortAudio without initializing host APIs.
func Load() error {
	loadMu.Lock()
	defer loadMu.Unlock()
	return load()
}

// Open loads and initializes PortAudio once per process.
func Open() (Audio, error) {
	loadMu.Lock()
	defer loadMu.Unlock()
	if initialized {
		return Audio{}, nil
	}
	if err := load(); err != nil {
		return Audio{}, err
	}
	var code int32
	quietly(func() { code = paInitialize() })
	if err := check(code, "initialize portaudio"); err != nil {
		return Audio{}, err
	}
	if callback == 0 {
		callback, callbackErr = native.NewCallback(dispatch)
		if callback == 0 && callbackErr == nil {
			callbackErr = native.ErrNoCallback
		}
	}
	initialized = true
	return Audio{}, nil
}

// load opens and binds the first usable PortAudio library from candidates or the system loader.
func load() error {
	if library != nil {
		return nil
	}
	if !native.Supported {
		return ErrUnsupported
	}
	var first error
	tried := map[string]bool{}
	try := func(candidate string) bool {
		if candidate == "" || tried[candidate] {
			return false
		}
		tried[candidate] = true
		if filepath.Base(candidate) != candidate && !fsx.IsFile(candidate) {
			return false
		}
		lib, err := native.Open(candidate, false)
		if err == nil {
			err = bind(lib)
		}
		if err != nil {
			if first == nil {
				first = err
			}
			return false
		}
		library = lib
		hookLogs(lib)
		return true
	}
	for _, candidate := range candidates() {
		if try(candidate) {
			return nil
		}
	}
	if try(native.Find("portaudio")) {
		return nil
	}
	if first == nil {
		first = errNoLibrary
	}
	return &LibraryError{Err: first}
}

// Devices returns all devices reported by PortAudio in index order.
func (Audio) Devices() ([]Device, error) {
	count := paGetDeviceCount()
	if err := check(count, "count devices"); err != nil {
		return nil, err
	}
	devices := make([]Device, 0, count)
	for i := range int(count) {
		dev, ok := deviceAt(i)
		if !ok {
			return nil, &Error{Op: "query device " + strconv.Itoa(i), Text: "no device information"}
		}
		devices = append(devices, dev)
	}
	return devices, nil
}

// Device resolves a selector (nil, index, or name) for the given direction.
func (a Audio) Device(selector any, dir Direction) (Device, error) {
	index, err := resolve(selector, dir)
	if err != nil {
		return Device{}, err
	}
	dev, ok := deviceAt(index)
	if !ok || dev.channels(dir) < 1 {
		return Device{}, &DeviceError{Selector: selector, Direction: dir}
	}
	return dev, nil
}

func (Audio) HostAPI(index int) (HostAPI, error) { return hostAPI(index) }

func hostAPI(index int) (HostAPI, error) {
	var info *paHostApiInfo
	if index >= 0 && index <= math.MaxInt32 {
		info = paGetHostApiInfo(int32(index))
	}
	if info == nil {
		return HostAPI{}, &Error{Op: "query host API " + strconv.Itoa(index), Text: "no such host API"}
	}
	return HostAPI{Name: native.Text(info.name)}, nil
}

// deviceAt returns the Device at index, or false if unavailable.
func deviceAt(index int) (Device, bool) {
	if index < 0 || index > math.MaxInt32 {
		return Device{}, false
	}
	info := paGetDeviceInfo(int32(index))
	if info == nil {
		return Device{}, false
	}
	name := native.Text(info.name)
	if !utf8.ValidString(name) {
		name = deviceName(name, info.hostAPI)
	}
	seconds := func(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }
	return Device{Name: name, Index: index, HostAPI: int(info.hostAPI), MaxInputChannels: int(info.maxInputChannels),
		MaxOutputChannels: int(info.maxOutputChannels), DefaultHighInputLatency: seconds(info.defaultHighInputLatency),
		DefaultHighOutputLatency: seconds(info.defaultHighOutputLatency), DefaultSampleRate: info.defaultSampleRate}, true
}

// resolve maps a device selector to a PortAudio device index.
func resolve(selector any, dir Direction) (int, error) {
	switch sel := selector.(type) {
	case nil:
		if dir == Input {
			return int(paGetDefaultInputDevice()), nil
		}
		return int(paGetDefaultOutputDevice()), nil
	case int:
		return sel, nil
	case string:
		devices, err := Audio{}.Devices()
		if err != nil {
			return 0, err
		}
		return match(devices, sel, dir)
	}
	return 0, fmt.Errorf("invalid portaudio device selector type %T: want nil, int, or string", selector)
}

// match finds the device matching query words in order within "name, host API", preferring an exact name match.
func match(devices []Device, query string, dir Direction) (int, error) {
	words := strings.Fields(strings.ToLower(query))
	names := map[int]string{}
	var ids, exact []int
	var lines []string
	for _, dev := range devices {
		if dev.channels(dir) <= 0 {
			continue
		}
		api, ok := names[dev.HostAPI]
		if !ok {
			host, err := hostAPI(dev.HostAPI)
			if err != nil {
				return 0, err
			}
			api, names[dev.HostAPI] = host.Name, host.Name
		}
		full := dev.Name + ", " + api
		rest, all := strings.ToLower(full), true
		for _, w := range words {
			at := strings.Index(rest, w)
			if at < 0 {
				all = false
				break
			}
			rest = rest[at+len(w):]
		}
		if !all {
			continue
		}
		ids = append(ids, dev.Index)
		lines = append(lines, "["+strconv.Itoa(dev.Index)+"] "+full)
		if strings.EqualFold(dev.Name, query) {
			exact = append(exact, dev.Index)
		}
	}
	switch {
	case len(ids) == 1:
		return ids[0], nil
	case len(exact) == 1:
		return exact[0], nil
	case len(ids) == 0:
		return 0, &DeviceError{Selector: query, Direction: dir}
	}
	return 0, &DeviceError{Selector: query, Direction: dir, Matches: lines}
}

// StreamParams configures an audio stream; zero values use device defaults.
type StreamParams struct {
	Device     any
	SampleRate float64
	BlockSize  int
	Channels   int
}

// CallbackFlags indicates stream status conditions passed to a callback.
type CallbackFlags uint32

func (f CallbackFlags) String() string {
	var names []string
	for _, n := range []struct {
		bit  CallbackFlags
		name string
	}{{0x2, "input overflow"}, {0x1, "input underflow"}, {0x8, "output overflow"}, {0x4, "output underflow"}, {0x10, "priming output"}} {
		if f&n.bit != 0 {
			names = append(names, n.name)
		}
	}
	return strings.Join(names, ", ")
}

// CallbackResult instructs PortAudio whether to continue, complete, or abort a stream.
type CallbackResult int32

const (
	Continue CallbackResult = 0
	Complete CallbackResult = 1
	Abort    CallbackResult = 2
)

// InputCallback receives captured audio blocks; the slice is owned by the caller.
type InputCallback func(in []int16, frames int, status CallbackFlags) CallbackResult

// outputCallback fills playback audio blocks; out is valid only until the callback returns.
type outputCallback func(out []int16, frames int, status CallbackFlags) CallbackResult

var (
	callback    uintptr
	callbackErr error
	streams     sync.Map
	nextID      atomic.Uintptr
)

// OpenInput opens a capture stream, using cb for asynchronous callbacks or nil for blocking reads.
func (Audio) OpenInput(p StreamParams, cb InputCallback) (*Stream, error) {
	return open(Input, p, cb, nil)
}

// OpenOutput opens a playback stream for blocking writes.
func (Audio) OpenOutput(p StreamParams) (*Stream, error) {
	return open(Output, p, nil, nil)
}

// open opens a 16-bit audio stream registered by numeric ID for callback dispatch.
func open(dir Direction, p StreamParams, onInput InputCallback, onOutput outputCallback) (*Stream, error) {
	op := "open " + dir.String() + " stream"
	if (onInput != nil || onOutput != nil) && callback == 0 {
		return nil, fmt.Errorf("%s with a callback: %w", op, callbackErr)
	}
	if p.SampleRate < 0 || p.BlockSize < 0 || p.Channels < 0 {
		return nil, fmt.Errorf("%s: negative sample rate, block size or channel count in %+v", op, p)
	}
	index, err := resolve(p.Device, dir)
	if err != nil {
		return nil, err
	}
	dev, ok := deviceAt(index)
	if !ok || dev.channels(dir) < 1 {
		return nil, &DeviceError{Selector: p.Device, Direction: dir}
	}
	channels, latency := cmpInt(p.Channels, dev.channels(dir)), dev.DefaultHighOutputLatency
	if dir == Input {
		latency = dev.DefaultHighInputLatency
	}
	rate := p.SampleRate
	if rate == 0 {
		rate = dev.DefaultSampleRate
	}
	params := &paStreamParameters{device: int32(index), channelCount: int32(channels), sampleFormat: paInt16, suggestedLatency: latency.Seconds()}
	id := nextID.Add(1)
	s := newStream(id, channels, onInput, onOutput)
	var in, out *paStreamParameters
	if dir == Input {
		in = params
	} else {
		out = params
	}
	cb := uintptr(0)
	if onInput != nil || onOutput != nil {
		cb = callback
	}
	streams.Store(id, s)
	var ptr uintptr
	var code int32
	quietly(func() { code = paOpenStream(&ptr, in, out, rate, uint(p.BlockSize), paNoFlag, cb, id) })
	if err := check(code, op); err != nil {
		streams.Delete(id)
		return nil, err
	}
	s.ptr = ptr
	if paGetStreamInfo(ptr) == nil {
		s.Close()
		return nil, &Error{Op: op, Text: "no stream information"}
	}
	return s, nil
}

func cmpInt(a, b int) int {
	if a != 0 {
		return a
	}
	return b
}

// dispatch routes PaStreamCallback invocations to the matching stream by ID.
func dispatch(input, output unsafe.Pointer, frameCount uintptr, _ unsafe.Pointer, statusFlags, userData uintptr) (result uintptr) {
	v, ok := streams.Load(userData)
	if !ok {
		return uintptr(Abort)
	}
	s := v.(*Stream)
	frames, status := int(uint32(frameCount)), CallbackFlags(uint32(statusFlags))
	n := frames * s.channels
	defer func() {
		if r := recover(); r != nil {
			log.Error().Str("error", fmt.Sprint(r)).Msg("portaudio stream callback panicked")
			result = uintptr(Abort)
		}
	}()
	if s.onInput != nil {
		data := make([]int16, n)
		if input != nil {
			copy(data, unsafe.Slice((*int16)(input), n))
		}
		return uintptr(s.onInput(data, frames, status))
	}
	if s.onOutput == nil || output == nil {
		return uintptr(Continue)
	}
	return uintptr(s.onOutput(unsafe.Slice((*int16)(output), n), frames, status))
}

// playback tracks a single active output buffer.
type playback struct {
	data   []int16
	frame  int
	stream *Stream
}

var (
	playMu  sync.Mutex
	playing *playback
)

func (p *playback) fill(out []int16, frames int, _ CallbackFlags) CallbackResult {
	n := min(len(p.data)-p.frame, frames, len(out))
	copy(out[:n], p.data[p.frame:p.frame+n])
	clear(out[n:])
	if n == 0 {
		return Abort
	}
	p.frame += n
	return Continue
}

// Play stops any active playback and plays a mono buffer on the default output device.
func (Audio) Play(data []int16, rate float64, blockSize int) error {
	playMu.Lock()
	defer playMu.Unlock()
	stopPlayback()
	p := &playback{data: data}
	s, err := open(Output, StreamParams{SampleRate: rate, BlockSize: blockSize, Channels: 1}, nil, p.fill)
	if err != nil {
		return err
	}
	if err := s.Start(); err != nil {
		s.Close()
		return err
	}
	p.stream, playing = s, p
	return nil
}

// Stop stops and closes the active playback stream.
func (Audio) Stop() {
	playMu.Lock()
	defer playMu.Unlock()
	stopPlayback()
}

// Cut immediately aborts and closes the active playback stream without blocking.
func Cut() {
	playMu.Lock()
	cut := playing
	playing = nil
	playMu.Unlock()
	if cut == nil {
		return
	}
	go func() {
		cut.stream.Abort()
		cut.stream.Close()
	}()
}

// Playback returns the active playback stream, or ErrNoPlayback if none is active.
func (Audio) Playback() (*Stream, error) {
	playMu.Lock()
	defer playMu.Unlock()
	if playing == nil {
		return nil, ErrNoPlayback
	}
	return playing.stream, nil
}

func stopPlayback() {
	if playing == nil {
		return
	}
	p := playing
	playing = nil
	p.stream.Stop()
	p.stream.Close()
}
