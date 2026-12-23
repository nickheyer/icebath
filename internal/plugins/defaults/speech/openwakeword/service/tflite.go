package service

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"unsafe"

	"github.com/lotekrelay/icebath/v2/internal/speech/native"
)

// errShape indicates an incompatible TFLite model tensor shape.
var errShape = errors.New("unexpected wake word model tensor shape")

// tflite binds the TensorFlow Lite C API functions.
type tflite struct {
	modelCreate  func(path *byte) uintptr
	create       func(model, options uintptr) uintptr
	allocate     func(interpreter uintptr) int32
	invoke       func(interpreter uintptr) int32
	input        func(interpreter uintptr, index int32) uintptr
	output       func(interpreter uintptr, index int32) uintptr
	byteSize     func(tensor uintptr) uintptr
	numDims      func(tensor uintptr) int32
	dim          func(tensor uintptr, index int32) int32
	resize       func(interpreter uintptr, index int32, dims *int32, numDims int32) int32
	copyFrom     func(tensor uintptr, data unsafe.Pointer, size uintptr) int32
	copyTo       func(tensor uintptr, data unsafe.Pointer, size uintptr) int32
	deleteInterp func(interpreter uintptr)
	deleteModel  func(model uintptr)
}

// library loads tensorflowlite_c from pyopen-wakeword using global symbol visibility for delegates.
func library(dir string) (*tflite, error) {
	own := filepath.Join(dir, "lib")
	path := first(own)
	if path == "" {
		goos := runtime.GOOS
		if goos == "android" {
			goos = "linux"
		}
		switch goos + "/" + runtime.GOARCH {
		case "linux/amd64", "linux/arm64", "windows/amd64", "darwin/arm64":
		default:
			return nil, fmt.Errorf("openWakeWord is unsupported on %s/%s (missing TensorFlow Lite library).", runtime.GOOS, runtime.GOARCH)
		}
		platform := filepath.Join(filepath.Dir(filepath.Clean(dir)), "lib", goos+"_"+runtime.GOARCH)
		if path = first(platform); path == "" {
			return nil, fmt.Errorf("TensorFlow Lite library not found in %s or %s. Reinstall openWakeWord with %s.", own,
				platform, reinstall)
		}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if bound, ok := libraries.Load(abs); ok {
		return bound.(*tflite), nil
	}
	lib, err := native.Open(abs, true)
	if err != nil {
		return nil, err
	}
	t := &tflite{}
	if err := lib.BindAll(map[string]any{"TfLiteModelCreateFromFile": &t.modelCreate, "TfLiteInterpreterCreate": &t.create,
		"TfLiteInterpreterAllocateTensors": &t.allocate, "TfLiteInterpreterInvoke": &t.invoke, "TfLiteInterpreterGetInputTensor": &t.input,
		"TfLiteInterpreterGetOutputTensor": &t.output, "TfLiteTensorByteSize": &t.byteSize, "TfLiteTensorNumDims": &t.numDims, "TfLiteTensorDim": &t.dim,
		"TfLiteInterpreterResizeInputTensor": &t.resize, "TfLiteTensorCopyFromBuffer": &t.copyFrom, "TfLiteTensorCopyToBuffer": &t.copyTo,
		"TfLiteInterpreterDelete": &t.deleteInterp, "TfLiteModelDelete": &t.deleteModel}); err != nil {
		return nil, err
	}
	bound, _ := libraries.LoadOrStore(abs, t)
	return bound.(*tflite), nil
}

// libraries caches loaded TFLite handles by path across the process.
var libraries sync.Map

// first returns the first tensorflowlite_c library file in dir.
func first(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if ok, _ := filepath.Match("*tensorflowlite_c.*", entry.Name()); ok && !entry.IsDir() {
			return filepath.Join(dir, entry.Name())
		}
	}
	return ""
}

// statuses maps TensorFlow Lite status codes to descriptions.
var statuses = []string{"", "error", "delegate error", "application error", "delegate data not found", "delegate data write error",
	"delegate data read error", "unresolved ops", "cancelled", "output shape not known"}

// stage wraps a loaded TFLite model, interpreter, and reusable output buffer.
type stage struct {
	t                  *tflite
	path               string
	model, interpreter uintptr
	in, out            uintptr
	buffer             []float32
}

func newStage(t *tflite, path string, shape []int32) (*stage, error) {
	s := &stage{t: t, path: path}
	held := native.CString(path)
	s.model = t.modelCreate(&held[0])
	runtime.KeepAlive(held)
	if s.model == 0 {
		return nil, s.failed("TfLiteModelCreateFromFile", 0)
	}
	if s.interpreter = t.create(s.model, 0); s.interpreter == 0 {
		s.release()
		return nil, s.failed("TfLiteInterpreterCreate", 0)
	}
	if len(shape) > 0 {
		if status := t.resize(s.interpreter, 0, unsafe.SliceData(shape), int32(len(shape))); status != 0 {
			s.release()
			return nil, s.failed("TfLiteInterpreterResizeInputTensor", status)
		}
	}
	if status := t.allocate(s.interpreter); status != 0 {
		s.release()
		return nil, s.failed("TfLiteInterpreterAllocateTensors", status)
	}
	if s.in = t.input(s.interpreter, 0); s.in == 0 {
		s.release()
		return nil, s.failed("TfLiteInterpreterGetInputTensor", 0)
	}
	if s.out = t.output(s.interpreter, 0); s.out == 0 {
		s.release()
		return nil, s.failed("TfLiteInterpreterGetOutputTensor", 0)
	}
	return s, nil
}

// failed formats a TFLite C API error for function and status.
func (s *stage) failed(function string, status int32) error {
	if status == 0 {
		return fmt.Errorf("%s: %s returned NULL", s.path, function)
	}
	text := s.path + ": " + function + " failed with status " + strconv.Itoa(int(status))
	if status > 0 && int(status) < len(statuses) {
		text += " (" + statuses[status] + ")"
	}
	return errors.New(text)
}

func (s *stage) shape(detail string) error { return fmt.Errorf("%s: %w: %s", s.path, errShape, detail) }

func (s *stage) open() bool { return s != nil && s.interpreter != 0 && s.model != 0 }

func (s *stage) release() {
	if s == nil {
		return
	}
	if s.interpreter != 0 {
		s.t.deleteInterp(s.interpreter)
		s.interpreter = 0
	}
	if s.model != 0 {
		s.t.deleteModel(s.model)
		s.model = 0
	}
	s.in, s.out = 0, 0
}

// probe inspects a TFLite model's first input rank and default float32 output element count.
func probe(t *tflite, path string) (rank, outputs int, err error) {
	held := native.CString(path)
	model := t.modelCreate(&held[0])
	runtime.KeepAlive(held)
	if model == 0 {
		return 0, 0, fmt.Errorf("%s: TfLiteModelCreateFromFile returned NULL", path)
	}
	defer t.deleteModel(model)
	interpreter := t.create(model, 0)
	if interpreter == 0 {
		return 0, 0, fmt.Errorf("%s: TfLiteInterpreterCreate returned NULL", path)
	}
	defer t.deleteInterp(interpreter)
	in := t.input(interpreter, 0)
	if in == 0 {
		return 0, 0, fmt.Errorf("%s: TfLiteInterpreterGetInputTensor returned NULL", path)
	}
	rank = int(t.numDims(in))
	if t.allocate(interpreter) == 0 {
		if out := t.output(interpreter, 0); out != 0 {
			outputs = int(t.byteSize(out) / 4)
		}
	}
	return rank, outputs, nil
}

// outputs returns the output tensor's float32 value count.
func (s *stage) outputs() int { return int(s.t.byteSize(s.out) / 4) }

// expect verifies that the input tensor byte size matches values float32 elements.
func (s *stage) expect(values int) error {
	if size := s.t.byteSize(s.in); size != uintptr(values)*4 {
		return s.shape(fmt.Sprintf("input tensor has %d bytes, want %d float32 values", size, values))
	}
	return nil
}

// run executes the TFLite interpreter on in; the returned slice is valid until the next run.
func (s *stage) run(in []float32) ([]float32, error) {
	if status := s.t.copyFrom(s.in, unsafe.Pointer(unsafe.SliceData(in)), uintptr(len(in))*4); status != 0 {
		return nil, s.failed("TfLiteTensorCopyFromBuffer", status)
	}
	if status := s.t.invoke(s.interpreter); status != 0 {
		return nil, s.failed("TfLiteInterpreterInvoke", status)
	}
	size := s.t.byteSize(s.out)
	if size == 0 || size%4 != 0 {
		return nil, s.shape(fmt.Sprintf("output tensor has %d bytes, not a multiple of 4", size))
	}
	n := int(size / 4)
	if cap(s.buffer) < n {
		s.buffer = make([]float32, n)
	}
	out := s.buffer[:n]
	if status := s.t.copyTo(s.out, unsafe.Pointer(&out[0]), size); status != 0 {
		return nil, s.failed("TfLiteTensorCopyToBuffer", status)
	}
	return out, nil
}

// shift moves values into the end of a buffer and drops its oldest values
func shift(buf, values []float32) {
	if len(values) >= len(buf) {
		copy(buf, values[len(values)-len(buf):])
		return
	}
	copy(buf, buf[len(values):])
	copy(buf[len(buf)-len(values):], values)
}
