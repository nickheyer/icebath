package voice

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"unsafe"

	"github.com/nickheyer/icebath/v2/internal/speech/native"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// How Discord wants sound: 48 kHz stereo in frames of 20 milliseconds, each sample two bytes
const (
	rate         = 48000
	channels     = 2
	frameLength  = 20
	frameSamples = rate / 1000 * frameLength
	frameBytes   = frameSamples * channels * 2
)

// What libopus is asked for and told: an encoder for sound of any kind, and the settings of one
const (
	opusAudio        = 2049
	opusSetBitrate   = 4002
	opusSetBandwidth = 4008
	opusSetFEC       = 4012
	opusSetLoss      = 4014
	opusSetSignal    = 4024
	opusFullBand     = 1105
	opusAnySignal    = -1000
)

// A packet of Opus that plays as silence, sent after speech so what plays it ends cleanly
var silence = []byte{0xf8, 0xff, 0xfe}

// The functions of libopus a call uses
type opus struct {
	encoderCreate  func(rate, channels, application int32, failure unsafe.Pointer) uintptr
	encoderDestroy func(state uintptr)
	encode         func(state uintptr, pcm unsafe.Pointer, samples int32, out unsafe.Pointer, room int32) int32
	decoderCreate  func(rate, channels int32, failure unsafe.Pointer) uintptr
	decoderDestroy func(state uintptr)
	decode         func(state uintptr, data unsafe.Pointer, length int32, pcm unsafe.Pointer, samples, fec int32) int32
	frames         func(data unsafe.Pointer, length int32) int32
	samples        func(data unsafe.Pointer, rate int32) int32
	explain        func(code int32) uintptr
	set            setter
}

// libopus once it is loaded, which stays loaded for as long as icebath runs; until then each call that needs it looks for it again, so
// one installed meanwhile is found without a restart
var (
	opusLoading sync.Mutex
	opusLoaded  *opus
)

// Where libopus may be: beside icebath on Windows, wherever the system keeps libraries, and where Homebrew puts it on a Mac. A place of
// its own is named only when the file is there, so a computer without it is told how to install it
func opusPlaces() []string {
	var places []string
	there := func(path string) {
		if _, err := os.Stat(path); err == nil {
			places = append(places, path)
		}
	}
	if runtime.GOOS == "windows" {
		if exe, err := os.Executable(); err == nil {
			dir, bundled := filepath.Dir(exe), "libopus-0.x64.dll"
			if runtime.GOARCH == "386" {
				bundled = "libopus-0.x86.dll"
			}
			there(filepath.Join(dir, "bin", bundled))
			there(filepath.Join(dir, "libopus-0.dll"))
		}
	}
	names := []string{"opus"}
	if runtime.GOOS == "windows" {
		names = append(names, "libopus-0", "libopus")
	}
	for _, name := range names {
		if found := native.Find(name); found != "" && !slices.Contains(places, found) {
			places = append(places, found)
		}
	}
	if runtime.GOOS == "darwin" {
		there("/opt/homebrew/lib/libopus.dylib")
		there("/usr/local/lib/libopus.dylib")
	}
	return places
}

// How a person gets libopus on this kind of computer
func opusHint() string {
	switch runtime.GOOS {
	case "darwin":
		return "Install it with `brew install opus`, then send /voice join again."
	case "windows":
		return "Put libopus-0.dll beside icebath.exe, then send /voice join again."
	}
	if proc.Termux() {
		return "Install it with `pkg install libopus`, then send /voice join again."
	}
	return "Install it with your package manager, such as `sudo apt install libopus0`, then send /voice join again."
}

// Loads libopus from the first place that holds one with what a call needs, once it is found
func loadOpus() (*opus, error) {
	opusLoading.Lock()
	defer opusLoading.Unlock()
	if opusLoaded != nil {
		return opusLoaded, nil
	}
	if !native.Supported {
		return nil, &Missing{Library: "libopus", Detail: native.ErrUnsupported.Error()}
	}
	detail := "it is not installed. " + opusHint()
	for _, place := range opusPlaces() {
		lib, err := native.Open(place, false)
		if err != nil {
			detail = err.Error()
			continue
		}
		o := &opus{}
		if err := lib.BindAll(map[string]any{
			"opus_encoder_create": &o.encoderCreate, "opus_encoder_destroy": &o.encoderDestroy, "opus_encode": &o.encode,
			"opus_decoder_create": &o.decoderCreate, "opus_decoder_destroy": &o.decoderDestroy, "opus_decode": &o.decode,
			"opus_packet_get_nb_frames": &o.frames, "opus_packet_get_samples_per_frame": &o.samples,
			"opus_strerror": &o.explain, "opus_encoder_ctl": &o.set,
		}); err != nil {
			detail = err.Error()
			continue
		}
		opusLoaded = o
		return o, nil
	}
	return nil, &Missing{Library: "libopus", Detail: detail}
}

// What libopus says a code it answered with means
func (o *opus) failure(code int32) error {
	return fmt.Errorf("libopus: %s", native.GoString(o.explain(code)))
}

// Turns sound into the Opus one call sends
type Encoder interface {
	// The packet of one frame of 48 kHz stereo sound
	Encode(pcm []byte) ([]byte, error)
}

// Turns the Opus one person in a call sends into sound
type Decoder interface {
	// The 48 kHz stereo sound of one packet
	Decode(packet []byte) ([]byte, error)
}

// What makes the encoder of a call and the decoder of each person heard in it
type Codec struct {
	Encoder func() (Encoder, error)
	Decoder func() (Decoder, error)
}

// The codec of Discord's calls as libopus gives it, loaded from the computer the first time it is asked for
var Opus = &Codec{
	Encoder: func() (Encoder, error) { return libEncoder() },
	Decoder: func() (Decoder, error) { return libDecoder() },
}

type encoder struct {
	lib   *opus
	state uintptr
}

// An encoder of speech and music at 128 kbit, mended against the loss of some packets
func libEncoder() (*encoder, error) {
	lib, err := loadOpus()
	if err != nil {
		return nil, err
	}
	var code int32
	state := lib.encoderCreate(rate, channels, opusAudio, unsafe.Pointer(&code))
	if code < 0 || state == 0 {
		return nil, lib.failure(code)
	}
	e := &encoder{lib: lib, state: state}
	runtime.SetFinalizer(e, func(e *encoder) { e.lib.encoderDestroy(e.state) })
	for _, setting := range [][2]int32{{opusSetBitrate, 128 * 1024}, {opusSetFEC, 1}, {opusSetLoss, 15}, {opusSetBandwidth, opusFullBand},
		{opusSetSignal, opusAnySignal}} {
		if code := configure(lib.set, state, setting[0], setting[1]); code < 0 {
			return nil, lib.failure(code)
		}
	}
	return e, nil
}

func (e *encoder) Encode(pcm []byte) ([]byte, error) {
	if len(pcm) < frameBytes {
		return nil, fmt.Errorf("a frame of sound holds %d bytes, not the %d of 20 milliseconds", len(pcm), frameBytes)
	}
	out := make([]byte, len(pcm))
	wrote := e.lib.encode(e.state, unsafe.Pointer(&pcm[0]), frameSamples, unsafe.Pointer(&out[0]), int32(len(out)))
	runtime.KeepAlive(pcm)
	if wrote < 0 {
		return nil, e.lib.failure(wrote)
	}
	return out[:wrote], nil
}

type decoder struct {
	lib   *opus
	state uintptr
}

func libDecoder() (*decoder, error) {
	lib, err := loadOpus()
	if err != nil {
		return nil, err
	}
	var code int32
	state := lib.decoderCreate(rate, channels, unsafe.Pointer(&code))
	if code < 0 || state == 0 {
		return nil, lib.failure(code)
	}
	d := &decoder{lib: lib, state: state}
	runtime.SetFinalizer(d, func(d *decoder) { d.lib.decoderDestroy(d.state) })
	return d, nil
}

func (d *decoder) Decode(packet []byte) ([]byte, error) {
	if len(packet) == 0 {
		return nil, fmt.Errorf("a packet of Opus holds nothing")
	}
	frames := d.lib.frames(unsafe.Pointer(&packet[0]), int32(len(packet)))
	if frames < 0 {
		return nil, d.lib.failure(frames)
	}
	each := d.lib.samples(unsafe.Pointer(&packet[0]), rate)
	if each < 0 {
		return nil, d.lib.failure(each)
	}
	pcm := make([]int16, max(int(frames*each)*channels, 1))
	wrote := d.lib.decode(d.state, unsafe.Pointer(&packet[0]), int32(len(packet)), unsafe.Pointer(&pcm[0]), frames*each, 0)
	runtime.KeepAlive(packet)
	if wrote < 0 {
		return nil, d.lib.failure(wrote)
	}
	return append([]byte(nil), unsafe.Slice((*byte)(unsafe.Pointer(&pcm[0])), int(wrote)*channels*2)...), nil
}
