// Package sherpa loads sherpa-onnx at runtime for offline TTS and keyword spotting.
package sherpa

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/speech/native"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Version is the pinned sherpa-onnx release version.
const Version = "1.13.8"

const releaseBase = "https://github.com/k2-fsa/sherpa-onnx/releases/download/v" + Version + "/sherpa-onnx-v" + Version + "-"

// archives maps target platforms to pinned CPU library archives.
var archives = sync.OnceValue(func() map[string]speech.Asset {
	return map[string]speech.Asset{
		"linux/amd64":   {Name: "linux-x64-shared-lib.tar.bz2", Size: 9816899, SHA256: "3892d184be41027e18165e67f549cd4e4cdd8dcd73ac5579e97afd55e14e30b6"},
		"linux/arm64":   {Name: "linux-aarch64-shared-cpu-lib.tar.bz2", Size: 12595068, SHA256: "fb98b80628a383909bf83626daca2e0d0ffc93bf1f7d222eaaa4282b388f072f"},
		"linux/riscv64": {Name: "linux-riscv64-shared.tar.bz2", Size: 15092445, SHA256: "56c379bdea52a785bd590ac7d4a70fc6806015375a014b957a0627e3bea628e5"},
		"darwin/arm64":  {Name: "osx-arm64-shared-lib.tar.bz2", Size: 8773198, SHA256: "ae77050cdae565496059d96f5ab33d77b397a0864282a4e4a26e3b3b3effb948"},
		"darwin/amd64":  {Name: "osx-x64-shared-lib.tar.bz2", Size: 10014197, SHA256: "0f88371565a06372889c76266e253abd1b415fcc6f98232cabd968933efb0711"},
		"windows/amd64": {Name: "win-x64-shared-MT-Release-lib.tar.bz2", Size: 8032957, SHA256: "b8eedf41bd6d3779218887b48367bb7a3ece5aaa7667f01f69ee823a12b0a9e7"},
		"windows/arm64": {Name: "win-arm64-shared-MT-Release-lib.tar.bz2", Size: 7622849, SHA256: "22cd2b2b5e35c1132abc74a91ee77f683645437382617af6a4bd5818b9c509f4"},
		"android/arm64": {Name: "android-aarch64-termux-shared.tar.bz2", Size: 16451109, SHA256: "ad7bac42adc6295293fe6d36475936afb227cdc757cf293c02a706f6aca4e0a2"},
	}
})

// gpuArchives maps target platforms to pinned CUDA 12 library archives.
var gpuArchives = sync.OnceValue(func() map[string]speech.Asset {
	return map[string]speech.Asset{
		"linux/amd64": {Name: "cuda-12.x-cudnn-9.x-onnxruntime1.28.2-linux-x64-gpu.tar.bz2", Size: 393010348,
			SHA256: "2132af1ae8c84c84f86ac091e4311839287851d2bf5e660332ebce3898a1e0b2"},
		"windows/amd64": {Name: "cuda-12.x-cudnn-9.x-onnxruntime1.28.2-win-x64-cuda.tar.bz2", Size: 595017373,
			SHA256: "066c5b54dbafaa1388001a9c9837ac1374dbba6d6678f193ca06aa0d8e94d8c3"},
	}
})

func archive(gpu bool) (speech.Asset, bool) {
	table := archives()
	if gpu {
		table = gpuArchives()
	}
	asset, ok := table[runtime.GOOS+"/"+runtime.GOARCH]
	if !ok {
		return speech.Asset{}, false
	}
	asset.URL = releaseBase + asset.Name
	asset.Name = "sherpa-onnx-v" + Version + "-" + asset.Name
	return asset, true
}

// Supported reports whether sherpa-onnx provides a library for this platform.
func Supported() bool {
	_, ok := archive(false)
	return ok && native.Supported
}

// Fetched reports whether a CPU or GPU sherpa-onnx library is already downloaded.
func Fetched(s *speech.Speech) bool {
	for _, gpu := range []bool{false, true} {
		if asset, ok := archive(gpu); ok && s.Fetched(asset) {
			return true
		}
	}
	return false
}

// LibrarySize returns the download size in bytes for this platform, or 0 if unsupported.
func LibrarySize(gpu bool) int64 {
	asset, _ := archive(gpu)
	return asset.Size
}

// Fetch downloads and extracts the sherpa-onnx library without loading it.
func Fetch(ctx context.Context, env httpx.Env, s *speech.Speech, gpu bool) error {
	asset, ok := archive(gpu)
	if !ok || !native.Supported {
		return errors.New("Local speech engine has no build for " + runtime.GOOS + "/" + runtime.GOARCH + ".")
	}
	_, err := s.Tree(ctx, env, asset)
	return err
}

func device(gpu bool) string {
	if gpu {
		return "GPU"
	}
	return "CPU"
}

// Module represents a loaded sherpa-onnx library bound to CPU or GPU.
type Module struct {
	gpu bool
	lib *native.Library
	api api
}

var loaded struct {
	sync.Mutex
	module *Module
}

// DeviceError is what Load returns when the process already runs the engine on the other device: one process loads the library
// once, for the GPU or for the CPU. Loaded is whether the running engine uses the GPU and Wanted whether the caller asked for it,
// so a caller that can work on either device loads again with Loaded.
type DeviceError struct{ Loaded, Wanted bool }

func (e *DeviceError) Error() string {
	return fmt.Sprintf("Local speech engine is already running on %s. Restart icebath to switch to %s.", device(e.Loaded), device(e.Wanted))
}

// Load downloads if needed and loads the process-wide sherpa-onnx module. It returns a *DeviceError when the module already runs
// on the other device.
func Load(ctx context.Context, env httpx.Env, s *speech.Speech, gpu bool) (*Module, error) {
	loaded.Lock()
	defer loaded.Unlock()
	if m := loaded.module; m != nil {
		if m.gpu != gpu {
			return nil, &DeviceError{Loaded: m.gpu, Wanted: gpu}
		}
		return m, nil
	}
	asset, ok := archive(gpu)
	if !ok || !native.Supported {
		if gpu {
			return nil, errors.New("Local speech engine has no GPU build for " + runtime.GOOS + "/" + runtime.GOARCH + ".")
		}
		return nil, errors.New("Local speech engine has no build for " + runtime.GOOS + "/" + runtime.GOARCH + ".")
	}
	tree, err := s.Tree(ctx, env, asset)
	if err != nil {
		return nil, err
	}
	name := map[string]string{"windows": "sherpa-onnx-c-api.dll", "darwin": "libsherpa-onnx-c-api.dylib"}[runtime.GOOS]
	if name == "" {
		name = "libsherpa-onnx-c-api.so"
	}
	lib, err := native.Open(filepath.Join(tree, strings.TrimSuffix(asset.Name, ".tar.bz2"), "lib", name), false)
	if err != nil {
		return nil, fmt.Errorf("Failed to load speech engine library: %w", err)
	}
	m := &Module{gpu: gpu, lib: lib}
	if err := lib.BindAll(m.api.table()); err != nil {
		return nil, fmt.Errorf("Failed to load speech engine library: %w", err)
	}
	loaded.module = m
	return m, nil
}

// api contains bound sherpa-onnx C API function pointers.
type api struct {
	createOfflineTts      func(config *cOfflineTtsConfig) uintptr
	destroyOfflineTts     func(tts uintptr)
	offlineTtsGenerate    func(tts uintptr, text *byte, config *cGenerationConfig, callback, arg uintptr) uintptr
	destroyGeneratedAudio func(audio uintptr)
	createKeywordSpotter  func(config *cKeywordSpotterConfig) uintptr
	destroyKeywordSpotter func(spotter uintptr)
	createKeywordStream   func(spotter uintptr) uintptr
	isKeywordStreamReady  func(spotter, stream uintptr) int32
	decodeKeywordStream   func(spotter, stream uintptr)
	resetKeywordStream    func(spotter, stream uintptr)
	getKeywordResult      func(spotter, stream uintptr) uintptr
	destroyKeywordResult  func(result uintptr)
	destroyOnlineStream   func(stream uintptr)
	onlineAcceptWaveform  func(stream uintptr, sampleRate int32, samples *float32, n int32)
}

func (a *api) table() map[string]any {
	return map[string]any{
		"SherpaOnnxCreateOfflineTts": &a.createOfflineTts, "SherpaOnnxDestroyOfflineTts": &a.destroyOfflineTts,
		"SherpaOnnxOfflineTtsGenerateWithConfig": &a.offlineTtsGenerate, "SherpaOnnxDestroyOfflineTtsGeneratedAudio": &a.destroyGeneratedAudio,
		"SherpaOnnxCreateKeywordSpotter": &a.createKeywordSpotter, "SherpaOnnxDestroyKeywordSpotter": &a.destroyKeywordSpotter,
		"SherpaOnnxCreateKeywordStream": &a.createKeywordStream, "SherpaOnnxIsKeywordStreamReady": &a.isKeywordStreamReady,
		"SherpaOnnxDecodeKeywordStream": &a.decodeKeywordStream, "SherpaOnnxResetKeywordStream": &a.resetKeywordStream,
		"SherpaOnnxGetKeywordResult": &a.getKeywordResult, "SherpaOnnxDestroyKeywordResult": &a.destroyKeywordResult,
		"SherpaOnnxDestroyOnlineStream": &a.destroyOnlineStream, "SherpaOnnxOnlineStreamAcceptWaveform": &a.onlineAcceptWaveform,
	}
}

func (m *Module) provider() string {
	if m.gpu {
		return "cuda"
	}
	return "cpu"
}

func requireFiles(paths ...string) error {
	for _, path := range paths {
		if !fsx.IsFile(path) {
			return fmt.Errorf("Missing speech model file: %s.", path)
		}
	}
	return nil
}

// VoiceType is the model_type metadata value required for VITS offline voices.
const VoiceType = "vits"

// VoiceOptions configures model files and synthesis parameters for an offline voice.
type VoiceOptions struct {
	Model       string
	Tokens      string
	DataDir     string
	NoiseScale  float32
	NoiseScaleW float32
	LengthScale float32
	Threads     int
}

// Voice represents a loaded offline TTS voice.
type Voice struct {
	api    *api
	mu     sync.Mutex
	handle uintptr
}

// NewVoice loads a VITS offline voice after validating its model_type metadata.
func (m *Module) NewVoice(o VoiceOptions) (*Voice, error) {
	if err := requireFiles(o.Model, o.Tokens); err != nil {
		return nil, err
	}
	stated, err := ReadModel(o.Model)
	if err != nil {
		return nil, err
	}
	if kind := strings.TrimSpace(stated.Metadata["model_type"]); kind != "" && !strings.EqualFold(kind, VoiceType) {
		return nil, fmt.Errorf("Voice model %s has model_type %q; only %s is supported.", o.Model, kind, VoiceType)
	}
	var held [][]byte
	config := &cOfflineTtsConfig{maxNumSentences: 1, silenceScale: 0.2}
	config.model.numThreads = int32(max(o.Threads, 1))
	config.model.provider = native.Chars(&held, m.provider())
	config.model.vits = cOfflineTtsVitsModelConfig{model: native.Chars(&held, o.Model), tokens: native.Chars(&held, o.Tokens),
		dataDir: native.Chars(&held, o.DataDir), noiseScale: o.NoiseScale, noiseScaleW: o.NoiseScaleW, lengthScale: o.LengthScale}
	handle := m.api.createOfflineTts(config)
	runtime.KeepAlive(held)
	if handle == 0 {
		return nil, fmt.Errorf("Speech engine rejected voice model %s.", o.Model)
	}
	return &Voice{api: &m.api, handle: handle}, nil
}

// Speak synthesizes text into mono float32 samples and returns the sample rate.
func (v *Voice) Speak(text string, speaker int, speed float32) ([]float32, int, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.handle == 0 {
		return nil, 0, errors.New("voice is closed")
	}
	var held [][]byte
	config := &cGenerationConfig{silenceScale: 0.2, speed: speed, sid: int32(speaker)}
	audio := v.api.offlineTtsGenerate(v.handle, native.Chars(&held, text), config, 0, 0)
	runtime.KeepAlive(held)
	if audio == 0 {
		return nil, 0, errors.New("speech engine produced no audio")
	}
	defer v.api.destroyGeneratedAudio(audio)
	generated := native.At[cGeneratedAudio](audio)
	return native.Floats(generated.samples, generated.n), int(generated.sampleRate), nil
}

func (v *Voice) Close() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.handle != 0 {
		v.api.destroyOfflineTts(v.handle)
		v.handle = 0
	}
}

// SpotterOptions configures model files and thresholds for streaming keyword spotting.
type SpotterOptions struct {
	Tokens, Encoder, Decoder, Joiner, KeywordsFile string
	Threshold                                      float64
	Threads                                        int
}

// Spotter detects keywords using a streaming transducer model.
type Spotter struct {
	mu     sync.Mutex
	api    *api
	handle uintptr
}

// NewSpotter creates a keyword spotter, reading feature dimension and sample rate from encoder metadata.
func (m *Module) NewSpotter(o SpotterOptions) (*Spotter, error) {
	if err := requireFiles(o.Tokens, o.Encoder, o.Decoder, o.Joiner); err != nil {
		return nil, err
	}
	encoder, err := ReadModel(o.Encoder)
	if err != nil {
		return nil, err
	}
	features := cFeatureConfig{}
	if len(encoder.Inputs) > 0 {
		features.featureDim = int32(encoder.Inputs[0].Last())
	}
	if rate, err := strconv.Atoi(strings.TrimSpace(encoder.Metadata["sample_rate"])); err == nil && rate > 0 {
		features.sampleRate = int32(rate)
	}
	if o.Threads <= 0 {
		return nil, fmt.Errorf("Keyword spotter requires at least 1 thread, got %d.", o.Threads)
	}
	// Non-zero threshold is required because the C API substitutes its own default for 0.
	if o.Threshold == 0 {
		return nil, errors.New("keyword threshold cannot be 0 because the C API substitutes its own default")
	}
	var held [][]byte
	config := &cKeywordSpotterConfig{
		featConfig: features,
		modelConfig: cOnlineModelConfig{transducerEncoder: native.Chars(&held, o.Encoder), transducerDecoder: native.Chars(&held, o.Decoder),
			transducerJoiner: native.Chars(&held, o.Joiner), tokens: native.Chars(&held, o.Tokens), numThreads: int32(o.Threads),
			provider: native.Chars(&held, "cpu")},
		keywordsThreshold: float32(o.Threshold), keywordsFile: native.Chars(&held, o.KeywordsFile),
	}
	handle := m.api.createKeywordSpotter(config)
	runtime.KeepAlive(held)
	if handle == 0 {
		return nil, errors.New("speech engine rejected keyword spotter settings")
	}
	return &Spotter{api: &m.api, handle: handle}, nil
}

func (k *Spotter) Close() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.handle != 0 {
		k.api.destroyKeywordSpotter(k.handle)
		k.handle = 0
	}
}

// Stream is a spotter's decoding stream.
type Stream struct {
	mu     sync.Mutex
	api    *api
	handle uintptr
}

func (k *Spotter) Stream() *Stream {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.handle == 0 {
		return &Stream{api: k.api}
	}
	return &Stream{api: k.api, handle: k.api.createKeywordStream(k.handle)}
}

func (s *Stream) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.handle != 0 {
		s.api.destroyOnlineStream(s.handle)
		s.handle = 0
	}
}

// Accept feeds normalized float32 samples at rate into the decoding stream.
func (s *Stream) Accept(rate int, samples []float32) {
	if len(samples) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.handle == 0 {
		return
	}
	s.api.onlineAcceptWaveform(s.handle, int32(rate), &samples[0], int32(len(samples)))
	runtime.KeepAlive(samples)
}

func (k *Spotter) Ready(s *Stream) bool {
	if s == nil {
		return false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if k.handle == 0 || s.handle == 0 {
		return false
	}
	return k.api.isKeywordStreamReady(k.handle, s.handle) != 0
}

func (k *Spotter) Decode(s *Stream) {
	if s == nil {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if k.handle == 0 || s.handle == 0 {
		return
	}
	k.api.decodeKeywordStream(k.handle, s.handle)
}

func (k *Spotter) Reset(s *Stream) {
	if s == nil {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if k.handle == 0 || s.handle == 0 {
		return
	}
	k.api.resetKeywordStream(k.handle, s.handle)
}

// Keyword returns the detected keyword, or empty if none was detected.
func (k *Spotter) Keyword(s *Stream) string {
	if s == nil {
		return ""
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if k.handle == 0 || s.handle == 0 {
		return ""
	}
	result := k.api.getKeywordResult(k.handle, s.handle)
	if result == 0 {
		return ""
	}
	defer k.api.destroyKeywordResult(result)
	return strings.TrimSpace(native.GoString(native.At[cKeywordResult](result).keyword))
}
